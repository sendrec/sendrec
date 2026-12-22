package video

import (
	"context"
	"encoding/json"
	"errors"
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

// A subtitle link signed before the hide is valid for an hour. It can't be
// revoked, so the object behind it has to go.
func TestTranscriptHidden_DB_KillsSubtitleLinksAlreadyIssued(t *testing.T) {
	const oldKey = "hide/captions.vtt"
	for _, tc := range []struct {
		name        string
		storage     *mockStorage
		wantRotated bool
	}{
		{"rotates", &mockStorage{}, true},
		{"delete fails", &mockStorage{deleteFailKey: oldKey}, true},
		{"upload fails", &mockStorage{uploadFileErr: errors.New("storage down")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := accountDB(t)
			ctx := context.Background()
			tc.storage.deleteCalled = make(chan string, 10)
			if _, err := pool.Exec(ctx,
				`INSERT INTO users (id, email, password, name) VALUES ($1, 'hide-links@example.com', 'x', 'Owner')`, testUserID); err != nil {
				t.Fatal(err)
			}
			var videoID string
			if err := pool.QueryRow(ctx,
				`INSERT INTO videos (user_id, title, file_key, share_token, content_type, status,
				     transcript_key, transcript_json, transcript_status, summary_status, summary_started_at, document, document_status)
				 VALUES ($1, 'v', 'hide/file.mp4', 'hidelinks001', 'video/mp4', 'ready',
				     $2, '[{"start":0,"end":2,"text":"spoken-words"}]', 'ready', 'processing', now(), 'the-document', 'ready')
				 RETURNING id`, testUserID, oldKey).Scan(&videoID); err != nil {
				t.Fatal(err)
			}

			h := NewHandler(pool, tc.storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
			r := chi.NewRouter()
			r.With(newAuthMiddleware()).Put("/api/videos/{id}/transcript-hidden", h.SetTranscriptHidden)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, authenticatedRequest(t, http.MethodPut, "/api/videos/"+videoID+"/transcript-hidden", []byte(`{"transcriptHidden":true}`)))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("hide: %d %s", rec.Code, rec.Body.String())
			}

			var key, summaryStatus, documentStatus string
			var hidden bool
			if err := pool.QueryRow(ctx,
				`SELECT transcript_key, transcript_hidden, summary_status, document_status FROM videos WHERE id = $1`, videoID,
			).Scan(&key, &hidden, &summaryStatus, &documentStatus); err != nil {
				t.Fatal(err)
			}
			if !hidden {
				t.Error("video is not hidden")
			}
			if (key != oldKey) != tc.wantRotated {
				t.Errorf("transcript_key = %q, rotated should be %v", key, tc.wantRotated)
			}
			if documentStatus != "ready" {
				t.Errorf("finished document was reset to %q", documentStatus)
			}
			if !tc.wantRotated {
				if len(tc.storage.deleteCalled) != 0 {
					t.Error("deleted an object the video still uses")
				}
				return
			}
			// The running summary job is tied to the old key and can't save.
			if summaryStatus != "pending" {
				t.Errorf("summary_status = %q, want pending", summaryStatus)
			}
			if len(tc.storage.deleteCalled) != 1 || <-tc.storage.deleteCalled != oldKey {
				t.Error("the object behind the issued links was not deleted")
			}
			var due bool
			if err := pool.QueryRow(ctx,
				`SELECT delete_after <= now() FROM retired_objects WHERE key = $1`, oldKey).Scan(&due); err != nil {
				t.Fatal(err)
			}
			if !due {
				t.Error("the old object is not due for the next sweep")
			}
		})
	}
}
