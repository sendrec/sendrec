package video

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The email gate covers the comments too: they quote and discuss the video.
func TestWatchCommentsDB_EmailGate(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	owner := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Owner') RETURNING id`, name+"@example.com")
	video := seedVideo(t, pool, owner, nil, name)
	token := name + "-tok"
	mustExec(t, pool, `UPDATE videos SET share_token = $2, comment_mode = 'anonymous', email_gate_enabled = true WHERE id = $1`, video, strings.ReplaceAll(token, "/", "-"))
	mustExec(t, pool, `INSERT INTO video_comments (video_id, body) VALUES ($1, 'secret remark')`, video)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	r := chi.NewRouter()
	r.Get("/api/watch/{shareToken}/comments", h.ListWatchComments)
	r.Post("/api/watch/{shareToken}/comments", h.PostWatchComment)
	call := func(method string, identified bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/watch/"+token+"/comments", strings.NewReader(`{"body":"hello"}`))
		if identified {
			req.AddCookie(gateCookie(t, token, "viewer@example.com"))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if rec := call(method, false); rec.Code != http.StatusForbidden {
			t.Errorf("%s without an email: %d %s, want 403", method, rec.Code, rec.Body.String())
		}
	}
	if rec := call(http.MethodGet, true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "secret remark") {
		t.Errorf("GET with an email: %d %s, want the comments", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPost, true); rec.Code != http.StatusCreated {
		t.Errorf("POST with an email: %d %s, want 201", rec.Code, rec.Body.String())
	}
}
