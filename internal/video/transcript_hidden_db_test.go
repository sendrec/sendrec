package video

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Hiding happens in the queries behind the public pages, so this runs against a
// real database. It skips when TEST_DATABASE_URL is unset.
func TestTranscriptHidden_DB_RemovesTranscriptFromPublicSurfacesOnly(t *testing.T) {
	pool := accountDB(t)
	ctx := context.Background()
	const token = "hidetranscr1"

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password, name) VALUES ($1, 'hide-transcript@example.com', 'x', 'Owner')`, testUserID); err != nil {
		t.Fatal(err)
	}
	var videoID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO videos (user_id, title, file_key, share_token, content_type, status,
		     transcript_key, transcript_json, transcript_status, summary, chapters, summary_status, document, document_status)
		 VALUES ($1, 'v', 'hide/file.mp4', $2, 'video/mp4', 'ready',
		     'hide/captions.vtt', '[{"start":0,"end":2,"text":"spoken-words"}]', 'ready',
		     'the-summary', '[{"title":"the-chapter","start":0}]', 'ready', 'the-document', 'ready')
		 RETURNING id`, testUserID, token).Scan(&videoID); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(pool, &mockStorage{downloadURL: "https://s3.example.com/object"}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	r := chi.NewRouter()
	r.Get("/watch/{shareToken}", h.WatchPage)
	r.Get("/embed/{shareToken}", h.EmbedPage)
	r.Get("/api/watch/{shareToken}", h.Watch)
	r.With(newAuthMiddleware()).Get("/api/videos/{id}", h.Get)
	r.With(newAuthMiddleware()).Get("/api/videos/{id}/transcript", h.GetTranscript)
	r.With(newAuthMiddleware()).Get("/api/videos/{id}/document", h.GetDocument)
	r.With(newAuthMiddleware()).Put("/api/videos/{id}/transcript-hidden", h.SetTranscriptHidden)

	public := func(path string) string {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d: %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	owner := func(method, path string, body []byte, want int) string {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, authenticatedRequest(t, method, path, body))
		if rec.Code != want {
			t.Fatalf("%s %s: expected %d, got %d: %s", method, path, want, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	shown := map[string][]string{
		"/watch/" + token:     {"spoken-words", "the-summary", "the-chapter", `<track kind="subtitles"`, `class="transcript-section"`},
		"/embed/" + token:     {"the-chapter", `<track kind="subtitles"`},
		"/api/watch/" + token: {"spoken-words", "the-summary", "the-chapter", "the-document", `"transcriptUrl"`},
	}
	check := func(visible bool) {
		t.Helper()
		for path, markers := range shown {
			body := public(path)
			for _, m := range markers {
				if strings.Contains(body, m) != visible {
					t.Errorf("%s: contains %q = %v, want %v", path, m, !visible, visible)
				}
			}
		}
	}

	check(true)

	owner(http.MethodPut, "/api/videos/"+videoID+"/transcript-hidden", []byte(`{"transcriptHidden":true}`), http.StatusNoContent)
	check(false)

	// A viewer's page must not poll for a transcript it will never be shown.
	var watch struct{ TranscriptStatus, SummaryStatus, DocumentStatus string }
	if err := json.Unmarshal([]byte(public("/api/watch/"+token)), &watch); err != nil {
		t.Fatal(err)
	}
	if watch.TranscriptStatus != "none" || watch.SummaryStatus != "none" || watch.DocumentStatus != "none" {
		t.Errorf("hidden statuses should read none, got %+v", watch)
	}

	// The owner keeps everything.
	if body := owner(http.MethodGet, "/api/videos/"+videoID, nil, http.StatusOK); !strings.Contains(body, `"transcriptHidden":true`) || !strings.Contains(body, `"transcriptStatus":"ready"`) {
		t.Errorf("owner's video lost its transcript state: %s", body)
	}
	if body := owner(http.MethodGet, "/api/videos/"+videoID+"/transcript", nil, http.StatusOK); !strings.Contains(body, "spoken-words") {
		t.Errorf("owner's transcript is gone: %s", body)
	}
	if body := owner(http.MethodGet, "/api/videos/"+videoID+"/document", nil, http.StatusOK); !strings.Contains(body, "the-document") {
		t.Errorf("owner's document is gone: %s", body)
	}

	owner(http.MethodPut, "/api/videos/"+videoID+"/transcript-hidden", []byte(`{"transcriptHidden":false}`), http.StatusNoContent)
	check(true)

	missing := "/api/videos/00000000-0000-0000-0000-000000000000"
	owner(http.MethodPut, missing+"/transcript-hidden", []byte(`{"transcriptHidden":true}`), http.StatusNotFound)
	owner(http.MethodGet, missing+"/document", nil, http.StatusNotFound)
	// An empty body must not silently reveal a hidden transcript.
	owner(http.MethodPut, "/api/videos/"+videoID+"/transcript-hidden", []byte(`{}`), http.StatusBadRequest)
}
