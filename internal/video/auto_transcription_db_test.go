package video

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sendrec/sendrec/internal/auth"
)

func TestAutoTranscriptionPreference(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	pool := accountDB(t)
	userID, orgID := seedUserAndOrg(t, pool)
	memberID := seedMember(t, pool, orgID, "member@example.test", "member")
	profile := auth.NewHandler(pool, "test-secret", false)
	storage := &mockStorage{headSize: 100, headType: "video/mp4", downloadToFileErr: errors.New("media unavailable")}
	videos := NewHandler(pool, storage, "", 0, 0, 0, 0, "test-secret", false)
	router := chi.NewRouter()
	router.Patch("/api/videos/{id}", videos.Update)

	request := func(handler http.HandlerFunc, method, path, body, user, org string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		ctx := auth.ContextWithUserID(req.Context(), user)
		if org != "" {
			ctx = auth.ContextWithOrg(ctx, org, "member")
		}
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(ctx))
		if rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec
	}
	checkProfile := func(user string, want bool) {
		t.Helper()
		rec := request(profile.GetUser, "GET", "/api/user", "", user, "")
		var got struct {
			Auto *bool `json:"autoTranscribeNewVideos"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Auto == nil || *got.Auto != want {
			t.Fatalf("want autoTranscribeNewVideos=%t, got %s", want, rec.Body.String())
		}
	}
	create := func(handler http.HandlerFunc, path, user, org string) string {
		t.Helper()
		rec := request(handler, "POST", path, `{"duration":10,"fileSize":100,"contentType":"video/mp4"}`, user, org)
		var created createResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
			t.Fatalf("invalid create response: %s", rec.Body.String())
		}
		return created.ID
	}

	checkProfile(userID, true)
	request(profile.UpdateUser, "PATCH", "/api/user", `{"autoTranscribeNewVideos":false}`, userID, "")
	request(profile.UpdateUser, "PATCH", "/api/user", `{"name":"Recorder"}`, userID, "")
	checkProfile(userID, false)
	checkProfile(memberID, true)
	rejected := httptest.NewRecorder()
	bad := httptest.NewRequest(http.MethodPatch, "/api/user", strings.NewReader(`{"autoTranscribeNewVideos":true,"retentionDays":1}`))
	profile.UpdateUser(rejected, bad.WithContext(auth.ContextWithUserID(bad.Context(), userID)))
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings update returned %d", rejected.Code)
	}
	checkProfile(userID, false)
	recording := create(videos.Create, "/api/videos", userID, "")
	upload := create(videos.Upload, "/api/videos/upload", userID, orgID)
	memberUpload := create(videos.Upload, "/api/videos/upload", memberID, orgID)
	request(profile.UpdateUser, "PATCH", "/api/user", `{"autoTranscribeNewVideos":true}`, userID, "")
	checkProfile(userID, true)
	next := create(videos.Create, "/api/videos", userID, "")

	for _, tc := range []struct{ id, user, org, want string }{
		{recording, userID, "", "none"}, {upload, userID, orgID, "none"},
		{memberUpload, memberID, orgID, "pending"}, {next, userID, "", "pending"},
	} {
		request(router.ServeHTTP, "PATCH", "/api/videos/"+tc.id, `{"status":"ready"}`, tc.user, tc.org)
		if got := str(readDerived(t, pool, tc.id).status); got != tc.want {
			t.Errorf("automatic transcript status for %s = %s, want %s", tc.id, got, tc.want)
		}
	}
}

func TestManualTranscriptionOnOptedOutVideo(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	pool := accountDB(t)
	owner, org := seedUserAndOrg(t, pool)
	member := seedMember(t, pool, org, "member@example.test", "member")
	id := seedVideo(t, pool, owner, &org, "manual")
	mustExecDB(t, pool, `UPDATE videos SET auto_transcribe=false, status='uploading', transcription_language='en' WHERE id=$1`, id)
	h := NewHandler(pool, &mockStorage{}, "", 0, 0, 0, 0, "test-secret", false)

	transcribe := func(user, role, body string, wantCode int, wantStatus, wantLanguage string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/videos/"+id+"/retranscribe", strings.NewReader(body))
		ctx := auth.ContextWithOrg(auth.ContextWithUserID(req.Context(), user), org, role)
		rec := httptest.NewRecorder()
		h.Retranscribe(rec, withURLParam(req.WithContext(ctx), "id", id))
		if rec.Code != wantCode {
			t.Fatalf("retranscribe returned %d, want %d: %s", rec.Code, wantCode, rec.Body.String())
		}
		if !exists(t, pool, `SELECT 1 FROM videos WHERE id=$1 AND transcript_status=$2 AND transcription_language=$3 AND NOT auto_transcribe`, id, wantStatus, wantLanguage) {
			t.Fatalf("want opted-out video with transcript status %s and language %s", wantStatus, wantLanguage)
		}
	}
	transcribe(owner, "owner", `{"language":"fr"}`, http.StatusNotFound, "none", "en")
	mustExecDB(t, pool, "UPDATE videos SET status='ready' WHERE id=$1", id)
	transcribe(member, "member", `{"language":"fr"}`, http.StatusNotFound, "none", "en")
	transcribe(owner, "owner", `{"language":"fr"}`, http.StatusAccepted, "pending", "fr")
	mustExecDB(t, pool, "UPDATE videos SET transcript_status='failed' WHERE id=$1", id)
	transcribe(owner, "owner", "", http.StatusAccepted, "pending", "fr")

	req := authenticatedMultipartRequest(t, "/", "file", "captions.vtt", []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nHello\n"))
	ctx := auth.ContextWithOrg(auth.ContextWithUserID(req.Context(), owner), org, "owner")
	rec := httptest.NewRecorder()
	h.UploadTranscript(rec, withURLParam(req.WithContext(ctx), "id", id))
	if rec.Code != http.StatusOK || !exists(t, pool, `SELECT 1 FROM videos WHERE id=$1 AND NOT auto_transcribe
		AND transcript_status='ready' AND transcript_json->0->>'text'='Hello'`, id) {
		t.Fatalf("caption upload failed to publish: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCaptionUploadSupersedesTranscription(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	audio := extractAudioAt
	extractAudioAt = func(_ context.Context, _, out string) error { return os.WriteFile(out, []byte("wav"), 0600) }
	t.Cleanup(func() { extractAudioAt = audio })

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"failure", errors.New("provider unavailable")},
		{"no speech", ErrNoAudio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := accountDB(t)
			user, _ := seedUserAndOrg(t, pool)
			id := seedVideo(t, pool, user, nil, "caption")
			mustExecDB(t, pool, "UPDATE videos SET auto_transcribe=false WHERE id=$1", id)
			s := newMemStorage(map[string]string{"caption/file.mp4": "video"})
			h := NewHandler(pool, s, "", 0, 0, 0, 0, "test-secret", false)
			ctx := auth.ContextWithUserID(context.Background(), user)
			r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
			w := httptest.NewRecorder()
			h.Retranscribe(w, withURLParam(r, "id", id))
			if w.Code != http.StatusAccepted {
				t.Fatal(w.Code, w.Body.String())
			}
			tr := hookTranscriber{
				stubTranscriber{available: true, segments: []TranscriptSegment{{End: 1, Text: "generated"}}, err: tc.err},
				func() {
					r := authenticatedMultipartRequest(t, "/", "file", "captions.vtt", []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nCorrected\n"))
					w := httptest.NewRecorder()
					h.UploadTranscript(w, withURLParam(r.WithContext(ctx), "id", id))
					if w.Code != http.StatusOK {
						t.Fatal(w.Code, w.Body.String())
					}
				},
			}
			processNextTranscription(ctx, pool, s, tr, true)
			if !exists(t, pool, `SELECT 1 FROM videos WHERE id=$1 AND transcript_status='ready'
				AND transcript_json->0->>'text'='Corrected' AND summary_status='none'`, id) {
				t.Fatal("worker superseded the uploaded captions")
			}
		})
	}
}

// Before migration 74, inserts omitted auto_transcribe and automatic enqueue
// wrote pending unconditionally. Those statements can still run during rollout.
func TestLegacyWritersRespectTranscriptionOptOut(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	mustExecDB(t, pool, "UPDATE users SET auto_transcribe=false WHERE id=$1", user)
	for _, scope := range []*string{nil, &org} {
		id := seedVideo(t, pool, user, scope, uniqueName(t))
		if !exists(t, pool, "SELECT 1 FROM videos WHERE id=$1 AND NOT auto_transcribe", id) {
			t.Error("legacy insert missed the creator's opt-out")
		}
	}

	id := seedVideo(t, pool, user, nil, "legacy-queue")
	mustExecDB(t, pool, "UPDATE videos SET auto_transcribe=false WHERE id=$1", id)
	mustExecDB(t, pool, "UPDATE users SET auto_transcribe=true WHERE id=$1", user)
	legacyEnqueue := func() {
		mustExecDB(t, pool, `UPDATE videos SET transcript_status='pending', updated_at=now() WHERE id=$1 AND status!='deleted'`, id)
	}
	check := func(want string) {
		t.Helper()
		if got := str(readDerived(t, pool, id).status); got != want {
			t.Errorf("transcript status = %s, want %s", got, want)
		}
	}
	legacyEnqueue()
	check("none")
	mustExecDB(t, pool, "UPDATE videos SET transcript_status='ready' WHERE id=$1", id)
	legacyEnqueue()
	check("ready")
	mustExecDB(t, pool, "UPDATE videos SET transcript_status='processing', transcript_started_at=now() WHERE id=$1", id)
	legacyEnqueue()
	check("processing")
	// A worker can retry an explicit request on the same media.
	mustExecDB(t, pool, "UPDATE videos SET transcript_status='pending', transcript_started_at=NULL WHERE id=$1", id)
	check("pending")
	// Editing replaces the media and invalidates even a pending manual job.
	mustExecDB(t, pool, "UPDATE videos SET media_version=media_version+1, transcript_status='pending', transcript_started_at=NULL WHERE id=$1", id)
	check("none")
}

func TestEditRespectsAutoTranscriptionOptOut(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	for _, job := range editJobs {
		t.Run(job.name, func(t *testing.T) {
			pool := accountDB(t)
			const key = "recordings/u/tok.webm"
			id := seedProcessingVideo(t, pool, key, "video/webm")
			mustExecDB(t, pool, `UPDATE videos SET auto_transcribe = false, transcript_key = 'old.vtt',
				transcript_json = '[]', transcript_status = 'ready' WHERE id = $1`, id)
			stubEdit(t, "edited")
			stubFrame(t, nil)
			job.run(context.Background(), pool, newMemStorage(map[string]string{key: "original"}), id, key, "video/webm")
			got := readDerived(t, pool, id)
			if got.version != 1 || got.transcript != nil || str(got.status) != "none" {
				t.Fatalf("after %s: version=%d, transcript=%s, status=%s", job.name, got.version, str(got.transcript), str(got.status))
			}
		})
	}
}

func TestWebcamRespectsAutoTranscriptionPreference(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	const screen, webcam = "screen.mp4", "webcam.webm"
	for _, tc := range []struct {
		name                          string
		webcamPresent, autoTranscribe bool
		wantStatus                    string
	}{
		{"composite opted out", true, false, "none"},
		{"composite opted in", true, true, "pending"},
		{"screen-only fallback opted out", false, false, "none"},
		{"screen-only fallback opted in", false, true, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := accountDB(t)
			id := seedProcessingVideo(t, pool, screen, "video/mp4")
			mustExecDB(t, pool, "UPDATE videos SET webcam_key=$2, auto_transcribe=$3 WHERE id=$1", id, webcam, tc.autoTranscribe)
			objects := map[string]string{screen: "screen recording"}
			if tc.webcamPresent {
				objects[webcam] = "webcam recording"
			}
			stubComposite(t, nil)
			stubFrame(t, nil)
			CompositeWithWebcam(context.Background(), pool, newMemStorage(objects), id, screen, webcam, "thumb.jpg", "video/mp4")
			if !exists(t, pool, `SELECT 1 FROM videos WHERE id=$1 AND status='ready' AND transcript_status=$4
				AND thumbnail_key IS NOT NULL AND (file_key <> $2) = $3`, id, screen, tc.webcamPresent, tc.wantStatus) {
				t.Fatalf("expected a playable video with the correct file, a thumbnail and transcript status %s", tc.wantStatus)
			}
		})
	}
}
