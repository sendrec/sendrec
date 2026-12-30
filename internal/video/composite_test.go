package video

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"
)

func expectWebcamCleared(mock pgxmock.PgxPoolIface) {
	mock.ExpectExec(`UPDATE videos SET webcam_key = NULL WHERE id = \$1 AND webcam_key = \$2`).
		WithArgs("video-123", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
}

// A fallback publishes the screen alone, so the webcam recording is deleted
// rather than left in the bucket with nothing pointing at it. #296.
func TestCompositeWithWebcam_FallbackDeletesWebcam(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	s := &mockStorage{downloadToFileErr: fmt.Errorf("s3 down"), deleteCalled: make(chan string, 4)}

	mock.ExpectExec(`UPDATE videos SET status = 'ready', processing_started_at = NULL`).
		WithArgs("video-123", webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec(`UPDATE videos SET webcam_key = NULL WHERE id = \$1 AND webcam_key = \$2`).
		WithArgs("video-123", "recordings/user/video_webcam.webm").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.webm", "recordings/user/video_webcam.webm", "recordings/user/video.jpg", "video/webm")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	close(s.deleteCalled)
	var deleted []string
	for k := range s.deleteCalled {
		deleted = append(deleted, k)
	}
	if !slices.Contains(deleted, "recordings/user/video_webcam.webm") {
		t.Errorf("want the webcam deleted, deleted %v", deleted)
	}
}

func TestWebcamFileKey(t *testing.T) {
	key := webcamFileKey("user-123", "abc123defghi", "video/webm")
	expected := "recordings/user-123/abc123defghi_webcam.webm"
	if key != expected {
		t.Errorf("expected %q, got %q", expected, key)
	}
}

func TestWebcamFileKey_MP4(t *testing.T) {
	key := webcamFileKey("user-123", "abc123defghi", "video/mp4")
	expected := "recordings/user-123/abc123defghi_webcam.mp4"
	if key != expected {
		t.Errorf("expected %q, got %q", expected, key)
	}
}

func TestCompositeWithWebcam_ScreenDownloadError(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	s := &mockStorage{downloadToFileErr: fmt.Errorf("s3 down")}

	// On error, should still set status to "ready" (fallback to screen-only)
	mock.ExpectExec(`UPDATE videos SET status = 'ready', processing_started_at = NULL`).
		WithArgs("video-123", webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	expectWebcamCleared(mock)

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.webm", "recordings/user/video_webcam.webm", "recordings/user/video.jpg", "video/webm")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestCompositeWithWebcam_FFmpegFailsFallsBackToReady(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	// Download succeeds but ffmpeg will fail (no actual video content)
	s := &mockStorage{}

	// On error, should still set status to "ready"
	mock.ExpectExec(`UPDATE videos SET status = 'ready', processing_started_at = NULL`).
		WithArgs("video-123", webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	expectWebcamCleared(mock)

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.webm", "recordings/user/video_webcam.webm", "recordings/user/video.jpg", "video/webm")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// A WebM screen recording with a webcam used to be composited to VP9, which
// libvpx encodes on about one core, and then transcoded to MP4 by the worker
// anyway. It now goes straight to H.264, once. #279.
func TestBuildCompositeArgs_EncodesH264ForEveryInput(t *testing.T) {
	for _, in := range []string{"s.webm", "s.mp4", "s.mov"} {
		args := buildCompositeArgs(in, "w.webm", "out.mp4")
		if !slices.Contains(args, "libx264") || slices.Contains(args, "libvpx-vp9") {
			t.Errorf("%s: want libx264 and no libvpx-vp9, got %v", in, args)
		}
		if i := slices.Index(args, "-c:a"); i < 0 || args[i+1] != "aac" {
			t.Errorf("%s: want AAC audio, got %v", in, args)
		}
	}
}

func TestCompositeKeepsWebcamMotionDuringScreenGap(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed locally")
	}

	runFFmpeg := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-loglevel", "error"}, args...)...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ffmpeg failed: %v: %s", err, stderr.String())
		}
		return out
	}

	dir := t.TempDir()
	screen := filepath.Join(dir, "screen.webm")
	webcam := filepath.Join(dir, "webcam.webm")
	output := filepath.Join(dir, "composite.mp4")
	runFFmpeg("-f", "lavfi", "-i", "color=black:size=320x240:rate=30:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-vf", "select='not(between(t,0.5,1.9))'", "-fps_mode", "vfr",
		"-c:v", "libvpx-vp9", "-c:a", "libopus", screen)
	// Encode a different gray level in every webcam frame so repeated frames
	// can be detected even though the final output always reports 60 fps.
	runFFmpeg("-f", "lavfi", "-i", "nullsrc=size=320x240:rate=30:duration=3,geq=lum='32+2*N':cb=128:cr=128",
		"-c:v", "libvpx-vp9", webcam)
	runFFmpeg(buildCompositeArgs(screen, webcam, output)...)

	const frameBytes = 4 // One cropped 2×2 grayscale sample inside the webcam overlay.
	pixels := runFFmpeg("-i", output, "-vf", "crop=2:2:160:100,format=gray",
		"-c:v", "rawvideo", "-threads", "1", "-fps_mode", "passthrough", "-f", "rawvideo", "-")
	if frames := len(pixels) / frameBytes; frames < 179 || frames > 181 {
		t.Fatalf("got %d output frames, want 3 seconds at 60 fps within one frame", frames)
	}
	// Sample from 0.6 to 1.8 seconds, entirely inside the screen gap.
	levels := make(map[byte]bool)
	for frame := 36; frame < 108; frame++ {
		levels[pixels[frame*frameBytes]] = true
	}
	if got := len(levels); got < 34 {
		t.Errorf("got %d distinct webcam frames during screen gap, want nearly all 36", got)
	}
}

func stubCompositeTools(t *testing.T) {
	t.Helper()
	origProbe, origOverlay, origStreams := probeVideoInfo, compositeOverlay, probeStreamDurations
	t.Cleanup(func() { probeVideoInfo, compositeOverlay, probeStreamDurations = origProbe, origOverlay, origStreams })
	probeVideoInfo = func(context.Context, string) (int, string, error) { return 30, "", nil }
	compositeOverlay = func(_ context.Context, _, _, out string) (string, error) {
		return "", os.WriteFile(out, []byte("mp4 bytes"), 0o600)
	}
	probeStreamDurations = func(context.Context, string) (streamDurations, error) { return streamDurations{}, nil }
}

func TestCompositeWithWebcam_WebMComesOutAsMP4(t *testing.T) {
	stubCompositeTools(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	s := &mockStorage{deleteCalled: make(chan string, 4)}

	mock.ExpectExec(`UPDATE videos SET capture_warning`).WithArgs("video-123", pgxmock.AnyArg(), webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	// Recorded as the MP4 the transcode worker would have produced, so it
	// does not pick the video up and encode it a second time.
	mock.ExpectExec(`INSERT INTO retired_objects`).WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectQuery(`WITH held AS .*file_key = \$3, content_type = 'video/mp4', file_size = \$4, cues_fixed = true, ios_normalized = true`).
		WithArgs("video-123", "recordings/user/video.webm", pgxmock.AnyArg(), int64(len("mp4 bytes"))).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(1))
	expectWebcamCleared(mock)

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.webm", "recordings/user/video_webcam.webm", "recordings/user/video.jpg", "video/webm")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	if len(s.uploadFileKeys) == 0 || !strings.HasPrefix(s.uploadFileKeys[0], "recordings/user/video.") || !strings.HasSuffix(s.uploadFileKeys[0], ".mp4") || s.uploadFileContentTypes[0] != "video/mp4" {
		t.Errorf("want the composite uploaded next to the screen as video/mp4, got %v %v", s.uploadFileKeys, s.uploadFileContentTypes)
	}
	close(s.deleteCalled)
	var deleted []string
	for k := range s.deleteCalled {
		deleted = append(deleted, k)
	}
	// The screen recording is retired by the switch, not deleted on the spot.
	if !slices.Equal(deleted, []string{"recordings/user/video_webcam.webm"}) {
		t.Errorf("want only the webcam deleted, deleted %v", deleted)
	}
}

// An MP4 screen recording keeps its type; the composite goes to a key of its
// own, so the screen recording stays intact until the switch.
func TestCompositeWithWebcam_MP4KeepsItsType(t *testing.T) {
	stubCompositeTools(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	s := &mockStorage{deleteCalled: make(chan string, 4)}

	mock.ExpectExec(`UPDATE videos SET capture_warning`).WithArgs("video-123", pgxmock.AnyArg(), webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	mock.ExpectExec(`INSERT INTO retired_objects`).WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectQuery(`WITH held AS .*file_key = \$3, file_size = \$4, updated_at`).
		WithArgs("video-123", "recordings/user/video.mp4", pgxmock.AnyArg(), int64(len("mp4 bytes"))).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(1))
	expectWebcamCleared(mock)

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.mp4", "recordings/user/video_webcam.mp4", "recordings/user/video.jpg", "video/mp4")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	if len(s.uploadFileKeys) == 0 || s.uploadFileKeys[0] == "recordings/user/video.mp4" || !strings.HasSuffix(s.uploadFileKeys[0], ".mp4") || s.uploadFileContentTypes[0] != "video/mp4" {
		t.Errorf("want the composite under a new .mp4 key, got %v %v", s.uploadFileKeys, s.uploadFileContentTypes)
	}
	close(s.deleteCalled)
	for k := range s.deleteCalled {
		if k == "recordings/user/video.mp4" {
			t.Error("deleted the screen recording instead of retiring it")
		}
	}
}

// A composite that has to give up publishes the screen alone, and says so on
// the video page rather than leaving the owner to notice the webcam is gone.
// #283.
func TestWebcamDroppedWarning_NamesTheLoss(t *testing.T) {
	if !strings.Contains(webcamDroppedWarning, "webcam") || !strings.Contains(webcamDroppedWarning, "screen") {
		t.Errorf("want the warning to say the webcam was dropped and the screen kept, got %q", webcamDroppedWarning)
	}
}

// The composite deadline grows with the recording, so a long one is not cut
// off at a flat ten minutes, but a bogus duration cannot hold a slot forever.
func TestCompositeTimeout(t *testing.T) {
	for _, c := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, 10 * time.Minute},
		{60, 12 * time.Minute},
		{300, 20 * time.Minute},
		{1 << 30, 10*time.Minute + compositeExtraCapSeconds*time.Second},
		{-5, 10 * time.Minute},
	} {
		if got := compositeTimeout(c.seconds); got != c.want {
			t.Errorf("compositeTimeout(%d) = %v, want %v", c.seconds, got, c.want)
		}
	}
}

// A composite that falls back publishes the screen recording alone. It still
// needs what a published video gets: a thumbnail and, where enabled, a
// transcript. Audit 3.5.
func TestCompositeWithWebcam_FallbackStillGetsThumbnailAndTranscript(t *testing.T) {
	t.Setenv("TRANSCRIPTION_ENABLED", "true")
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	s := &mockStorage{downloadToFileErr: fmt.Errorf("s3 down")}

	mock.ExpectExec(`UPDATE videos SET status = 'ready', processing_started_at = NULL`).
		WithArgs("video-123", webcamDroppedWarning, pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	expectWebcamCleared(mock)
	mock.ExpectQuery(`SELECT file_key, media_version FROM videos`).WithArgs("video-123").
		WillReturnRows(pgxmock.NewRows([]string{"file_key", "media_version"}).AddRow("recordings/user/video.webm", 0))
	mock.ExpectExec(`UPDATE videos SET transcript_status = 'pending'`).
		WithArgs("video-123").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	CompositeWithWebcam(context.Background(), mock, s, "video-123",
		"recordings/user/video.webm", "recordings/user/video_webcam.webm", "recordings/user/video.jpg", "video/webm")

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
	// One download for the composite, one for the thumbnail of the screen.
	if s.downloadToFileCount != 2 {
		t.Errorf("want the thumbnail to try the screen recording too, downloads = %d", s.downloadToFileCount)
	}
}
