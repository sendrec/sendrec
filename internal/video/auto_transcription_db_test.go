package video

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

func TestAutoTranscriptionPreference(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	pool := accountDB(t)
	userID, orgID := seedUserAndOrg(t, pool)
	memberID := seedMember(t, pool, orgID, "member@example.test", "member")
	profile := auth.NewHandler(pool, "test-secret", false)
	videos := NewHandler(pool, &mockStorage{}, "", 0, 0, 0, 0, "test-secret", false)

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

	for _, tc := range []struct{ id, want string }{
		{recording, "none"}, {upload, "none"}, {memberUpload, "pending"}, {next, "pending"},
	} {
		videos.EnqueueJob(context.Background(), JobTypeTranscribe, tc.id, nil)
		if got := str(readDerived(t, pool, tc.id).status); got != tc.want {
			t.Errorf("automatic transcript status for %s = %s, want %s", tc.id, got, tc.want)
		}
	}

	mustExecDB(t, pool, "UPDATE videos SET status = 'ready' WHERE id = $1", recording)
	req := httptest.NewRequest(http.MethodPost, "/api/videos/"+recording+"/retranscribe", nil)
	req = withURLParam(req.WithContext(auth.ContextWithUserID(req.Context(), userID)), "id", recording)
	rec := httptest.NewRecorder()
	videos.Retranscribe(rec, req)
	if rec.Code != http.StatusAccepted || str(readDerived(t, pool, recording).status) != "pending" {
		t.Fatalf("explicit transcription failed to queue: %d %s", rec.Code, rec.Body.String())
	}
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

func TestWebcamRespectsAutoTranscriptionOptOut(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	const screen, webcam = "screen.mp4", "webcam.webm"
	for _, mode := range []string{"composite", "screen-only fallback"} {
		t.Run(mode, func(t *testing.T) {
			pool := accountDB(t)
			id := seedProcessingVideo(t, pool, screen, "video/mp4")
			mustExecDB(t, pool, "UPDATE videos SET webcam_key=$2, auto_transcribe=false WHERE id=$1", id, webcam)
			objects := map[string]string{screen: "screen recording"}
			if mode == "composite" {
				objects[webcam] = "webcam recording"
			}
			stubComposite(t, nil)
			stubFrame(t, nil)
			CompositeWithWebcam(context.Background(), pool, newMemStorage(objects), id, screen, webcam, "thumb.jpg", "video/mp4")
			if !exists(t, pool, `SELECT 1 FROM videos WHERE id=$1 AND status='ready' AND transcript_status='none'
				AND thumbnail_key IS NOT NULL AND (file_key <> $2) = $3`, id, screen, mode == "composite") {
				t.Fatal("expected a playable video with the correct file, a thumbnail and no transcript")
			}
		})
	}
}
