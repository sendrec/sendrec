package video

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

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
