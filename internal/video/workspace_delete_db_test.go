package video

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sendrec/sendrec/internal/auth"
)

func deleteWorkspaceAs(h *Handler, userID, orgID string) *httptest.ResponseRecorder {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", orgID)
	ctx := context.WithValue(auth.ContextWithUserID(context.Background(), userID), chi.RouteCtxKey, rctx)
	rec := httptest.NewRecorder()
	h.DeleteWorkspace(rec, httptest.NewRequest(http.MethodDelete, "/", nil).WithContext(ctx))
	return rec
}

// seedWorkspace makes a paid workspace Alice owns and Bob belongs to, with one
// viewed video from each.
func seedWorkspace(t *testing.T, pool *pgxpool.Pool, name string) (alice, bob, org string) {
	t.Helper()
	alice = mustID(t, pool, `INSERT INTO users (email, password, name, creem_subscription_id) VALUES ($1, 'x', 'Alice', 'sub_alice') RETURNING id`, name+"-alice@example.com")
	bob = mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Bob') RETURNING id`, name+"-bob@example.com")
	org = mustID(t, pool, `INSERT INTO organizations (name, slug, creem_subscription_id) VALUES ('Team', $1, 'sub_team') RETURNING id`, name+"-team")
	mustExec(t, pool, `INSERT INTO organization_members (organization_id, user_id, role) VALUES ($1, $2, 'owner'), ($1, $3, 'admin')`, org, alice, bob)
	for user, prefix := range map[string]string{alice: name + "/alice-team", bob: name + "/bob-team"} {
		v := seedVideo(t, pool, user, &org, prefix)
		mustExec(t, pool, `INSERT INTO video_views (video_id, viewer_hash) VALUES ($1, 'h')`, v)
		mustExec(t, pool, `INSERT INTO view_milestones (video_id, viewer_hash, milestone) VALUES ($1, 'h', 25)`, v)
		mustExec(t, pool, `INSERT INTO segment_engagement (video_id, segment_index) VALUES ($1, 0)`, v)
		mustExec(t, pool, `INSERT INTO cta_clicks (video_id, viewer_hash) VALUES ($1, 'h')`, v)
	}
	return alice, bob, org
}

func TestDeleteWorkspace_RemovesItsVideosFilesAndSubscription(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	alice, bob, org := seedWorkspace(t, pool, name)
	personal := seedVideo(t, pool, alice, nil, name+"/alice-personal")
	mustExec(t, pool, `INSERT INTO organization_invites (organization_id, email, role, invited_by, token_hash, expires_at) VALUES ($1, 'x@example.com', 'member', $2, $3, now() + interval '1 day')`, org, alice, name)
	mustExec(t, pool, `INSERT INTO user_branding (user_id, logo_key) VALUES ($1, $2)`, alice, name+"/alice-personal-brand.png")

	storage := &mockStorage{deleteCalled: make(chan string, 64)}
	canceler := &fakeCanceler{}
	h := NewHandler(pool, storage, "https://example.com", 0, 0, 0, 0, "secret", false)
	h.SetSubscriptionCanceler(canceler)

	if rec := deleteWorkspaceAs(h, alice, org); rec.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d: %s", rec.Code, rec.Body)
	}

	if exists(t, pool, `SELECT 1 FROM organizations WHERE id = $1`, org) || exists(t, pool, `SELECT 1 FROM videos WHERE organization_id = $1`, org) {
		t.Error("the workspace or its videos still exist")
	}
	if !slices.Equal(canceler.canceled, []string{"sub_team"}) {
		t.Errorf("canceled %v, want only the workspace's subscription", canceler.canceled)
	}
	for _, id := range []string{alice, bob} {
		if !exists(t, pool, `SELECT 1 FROM users WHERE id = $1`, id) {
			t.Errorf("user %s was deleted with the workspace", id)
		}
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND status = 'ready'`, personal) {
		t.Error("the owner's personal video was deleted with the workspace")
	}

	deleted := drainDeletes(storage)
	for _, prefix := range []string{name + "/alice-team", name + "/bob-team"} {
		for _, suffix := range []string{"/file.mp4", "/thumb.jpg", "/transcript.vtt", "/webcam.webm", "/logo.png"} {
			if !slices.Contains(deleted, prefix+suffix) {
				t.Errorf("object %s was not deleted", prefix+suffix)
			}
			if !exists(t, pool, `SELECT 1 FROM retired_objects WHERE key = $1`, prefix+suffix) {
				t.Errorf("object %s was not handed to the sweep", prefix+suffix)
			}
		}
	}
	for _, k := range deleted {
		if strings.HasPrefix(k, name+"/alice-personal") {
			t.Errorf("deleted a personal object %s", k)
		}
	}
}

func TestDeleteWorkspace_StopsWhenTheSubscriptionCannotBeCanceled(t *testing.T) {
	pool := accountDB(t)
	alice, _, org := seedWorkspace(t, pool, uniqueName(t))
	h := NewHandler(pool, &mockStorage{}, "https://example.com", 0, 0, 0, 0, "secret", false)
	h.SetSubscriptionCanceler(&fakeCanceler{err: errors.New("creem down")})

	if rec := deleteWorkspaceAs(h, alice, org); rec.Code != http.StatusBadGateway {
		t.Fatalf("want 502, got %d: %s", rec.Code, rec.Body)
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE organization_id = $1 AND status = 'ready'`, org) {
		t.Error("videos were deleted although the subscription is still active")
	}
}

func TestDeleteWorkspace_IsForOwnersOnly(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	_, bob, org := seedWorkspace(t, pool, name)
	outsider := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Eve') RETURNING id`, name+"-eve@example.com")
	canceler := &fakeCanceler{}
	h := NewHandler(pool, &mockStorage{}, "https://example.com", 0, 0, 0, 0, "secret", false)
	h.SetSubscriptionCanceler(canceler)

	if rec := deleteWorkspaceAs(h, bob, org); rec.Code != http.StatusForbidden {
		t.Errorf("admin: want 403, got %d", rec.Code)
	}
	if rec := deleteWorkspaceAs(h, outsider, org); rec.Code != http.StatusNotFound {
		t.Errorf("outsider: want 404, got %d", rec.Code)
	}
	if len(canceler.canceled) != 0 || !exists(t, pool, `SELECT 1 FROM organizations WHERE id = $1`, org) {
		t.Error("the workspace was touched by someone who does not own it")
	}
}
