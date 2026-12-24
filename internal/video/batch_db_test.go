package video

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

func TestPersonalBatchDB_RespectsWorkspaceScope(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	user := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Alice') RETURNING id`, name+"@example.com")
	org := mustID(t, pool, `INSERT INTO organizations (name, slug) VALUES ('Acme', $1) RETURNING id`, name)
	personal := seedVideo(t, pool, user, nil, name+"/personal")
	workspace := seedVideo(t, pool, user, &org, name+"/workspace")
	folder := mustID(t, pool, `INSERT INTO folders (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	tag := mustID(t, pool, `INSERT INTO tags (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	mustExec(t, pool, `UPDATE videos SET folder_id = $1 WHERE id = $2`, folder, workspace)
	mustExec(t, pool, `INSERT INTO video_tags (video_id, tag_id) VALUES ($1, $2)`, workspace, tag)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	post := func(handler http.HandlerFunc, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(auth.ContextWithUserID(req.Context(), user)))
		if rec.Code != want {
			t.Errorf("status = %d, want %d: %s", rec.Code, want, rec.Body)
		}
		return rec
	}

	post(h.BatchSetFolder, batchFolderRequest{VideoIDs: []string{personal}, FolderID: &folder}, http.StatusNotFound)
	post(h.BatchSetTags, batchTagsRequest{VideoIDs: []string{personal}, TagIDs: []string{tag}}, http.StatusBadRequest)

	personalFolder := mustID(t, pool, `INSERT INTO folders (user_id, name) VALUES ($1, 'Personal') RETURNING id`, user)
	personalTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'Personal') RETURNING id`, user)
	both := []string{personal, workspace}
	post(h.BatchSetFolder, batchFolderRequest{VideoIDs: both, FolderID: &personalFolder}, http.StatusNoContent)
	post(h.BatchSetTags, batchTagsRequest{VideoIDs: both, TagIDs: []string{personalTag}}, http.StatusNoContent)
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND folder_id = $2`, personal, personalFolder) {
		t.Error("personal folder not updated")
	}
	if !exists(t, pool, `SELECT 1 FROM video_tags WHERE video_id = $1 AND tag_id = $2`, personal, personalTag) {
		t.Error("personal tags not updated")
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND folder_id = $2`, workspace, folder) {
		t.Error("workspace folder changed")
	}
	if !exists(t, pool, `SELECT 1 FROM video_tags WHERE video_id = $1 AND tag_id = $2`, workspace, tag) {
		t.Error("workspace tags changed")
	}

	rec := post(h.BatchDelete, batchRequest{VideoIDs: []string{workspace}}, http.StatusOK)
	var resp batchDeleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Deleted != 0 || !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND status = 'ready'`, workspace) {
		t.Errorf("workspace video affected by personal delete, deleted = %d", resp.Deleted)
	}
}

func TestBatchSetTagsDB_ChangesOnlyTheCallersVideos(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	alice := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Alice') RETURNING id`, name+"-alice@example.com")
	bob := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Bob') RETURNING id`, name+"-bob@example.com")
	mine := seedVideo(t, pool, alice, nil, name+"/alice")
	other := seedVideo(t, pool, bob, nil, name+"/bob")
	oldTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'old') RETURNING id`, alice)
	keptTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'kept') RETURNING id`, alice)
	newTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'new') RETURNING id`, alice)
	bobsTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'bob') RETURNING id`, bob)
	mustExec(t, pool, `INSERT INTO video_tags (video_id, tag_id) VALUES ($1, $2), ($1, $3), ($4, $5)`, mine, oldTag, keptTag, other, bobsTag)

	h := NewHandler(pool, &mockStorage{}, "https://example.com", 0, 0, 0, 0, "secret", false)
	setTags := func(tags ...string) {
		t.Helper()
		body, _ := json.Marshal(batchTagsRequest{VideoIDs: []string{mine, other}, TagIDs: tags})
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
		req = req.WithContext(auth.ContextWithUserID(req.Context(), alice))
		rec := httptest.NewRecorder()
		h.BatchSetTags(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
	}
	tagsOf := func(video string) string {
		t.Helper()
		return mustID(t, pool, `SELECT COALESCE(string_agg(t.name, ',' ORDER BY t.name), '') FROM video_tags vt JOIN tags t ON t.id = vt.tag_id WHERE vt.video_id = $1`, video)
	}

	setTags(keptTag, newTag)
	if got := tagsOf(mine); got != "kept,new" {
		t.Errorf("own video tags = %q, want kept,new", got)
	}
	if got := tagsOf(other); got != "bob" {
		t.Errorf("other user's video tags = %q, want bob", got)
	}

	setTags()
	if got := tagsOf(mine); got != "" {
		t.Errorf("own video tags after clearing = %q", got)
	}
	if got := tagsOf(other); got != "bob" {
		t.Errorf("other user's video tags after clearing = %q, want bob", got)
	}
}
