package video

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sendrec/sendrec/internal/auth"
)

func TestVideoFolderDB_LegacyWorkspaceLinkIsUnfiled(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	member := seedMember(t, pool, org, "member@example.com", "member")
	home := mustID(t, pool, `INSERT INTO folders (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	team := mustID(t, pool, `INSERT INTO folders (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	legacy := seedVideo(t, pool, user, nil, "legacy")
	filed := seedVideo(t, pool, user, nil, "filed")
	shared := seedVideo(t, pool, member, &org, "shared")
	mustExec(t, pool, `UPDATE videos SET folder_id = $1 WHERE id IN ($2, $3)`, team, legacy, shared)
	mustExec(t, pool, `UPDATE videos SET folder_id = $1 WHERE id = $2`, home, filed)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	var detail listItem
	getJSONAs(t, user, "/api/videos/{id}", "/api/videos/"+legacy, h.Get, &detail)
	if detail.FolderID != nil {
		t.Errorf("personal video returned workspace folder %s", *detail.FolderID)
	}

	var items []listItem
	getJSONAs(t, user, "/api/videos", "/api/videos?folder_id=unfiled", h.List, &items)
	if len(items) != 1 || items[0].ID != legacy || items[0].FolderID != nil {
		t.Error("expected only the legacy video with a null folder in Unfiled")
	}
	getJSONAs(t, user, "/api/videos", "/api/videos?folder_id="+team, h.List, &items)
	if len(items) != 0 {
		t.Error("workspace folder matched a personal video")
	}
	getJSONAs(t, user, "/api/videos", "/api/videos?folder_id="+home, h.List, &items)
	if len(items) != 1 || items[0].ID != filed || items[0].FolderID == nil || *items[0].FolderID != home {
		t.Error("personal folder lost its video")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/videos?folder_id="+team, nil)
	ctx := auth.ContextWithUserID(req.Context(), user)
	rec := httptest.NewRecorder()
	h.List(rec, req.WithContext(auth.ContextWithOrg(ctx, org, "owner")))
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != shared || items[0].FolderID == nil || *items[0].FolderID != team {
		t.Errorf("workspace folder lost a teammate's video: %d %s", rec.Code, rec.Body)
	}
}

// GET /api/videos/{id} shows exactly the videos the list would, in the same shape.
func TestGetVideoDB_SameScopeAsTheList(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	owner := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Owner') RETURNING id`, name+"@example.com")
	other := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Other') RETURNING id`, name+"-other@example.com")
	org := mustID(t, pool, `INSERT INTO organizations (name, slug) VALUES ('Acme', $1) RETURNING id`, name)
	personal := seedVideo(t, pool, owner, nil, name+"/personal")
	inOrg := seedVideo(t, pool, owner, &org, name+"/org")
	deleted := seedVideo(t, pool, owner, nil, name+"/deleted")
	mustExec(t, pool, `UPDATE videos SET status = 'deleted' WHERE id = $1`, deleted)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	r := chi.NewRouter()
	r.Get("/api/videos", h.List)
	r.Get("/api/videos/{id}", h.Get)
	get := func(userID, orgID, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		ctx := auth.ContextWithUserID(req.Context(), userID)
		if orgID != "" {
			ctx = auth.ContextWithOrg(ctx, orgID, "member")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req.WithContext(ctx))
		return rec
	}

	for _, tc := range []struct {
		name, user, org, video string
		want                   int
	}{
		{"own video", owner, "", personal, http.StatusOK},
		{"workspace video", other, org, inOrg, http.StatusOK},
		{"workspace video from the personal library", owner, "", inOrg, http.StatusNotFound},
		{"personal video from the workspace", owner, org, personal, http.StatusNotFound},
		{"someone else's video", other, "", personal, http.StatusNotFound},
		{"deleted video", owner, "", deleted, http.StatusNotFound},
		{"not an id", owner, "", "nope", http.StatusNotFound},
	} {
		if rec := get(tc.user, tc.org, "/api/videos/"+tc.video); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}

	list, one := get(owner, "", "/api/videos").Body.String(), get(owner, "", "/api/videos/"+personal).Body.String()
	if list != "["+one[:len(one)-1]+"]\n" {
		t.Errorf("list and single video differ:\n%s\n%s", list, one)
	}
}
