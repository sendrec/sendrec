package video

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sendrec/sendrec/internal/database"
)

type TranscriptSegment struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker,omitempty"`
}

// These fields describe one published transcript. Its publisher separately
// decides whether to queue a summary for the new captions.
const clearCaptionDerivedFields = `summary = NULL, chapters = NULL, summary_started_at = NULL,
	document = NULL, document_status = 'none', document_started_at = NULL,
	suggested_title = NULL, title_suggested_at = NULL`

func transcriptFileKey(userID, shareToken string) string {
	return fmt.Sprintf("recordings/%s/%s.vtt", userID, shareToken)
}

func isTranscriptionEnabled() bool {
	return os.Getenv("TRANSCRIPTION_ENABLED") == "true"
}

func isTranscriptionAvailable(t Transcriber) bool {
	if !isTranscriptionEnabled() {
		return false
	}
	return t != nil && t.Available()
}

var errNoAudio = fmt.Errorf("video has no audio stream")

func hasAudioStream(ctx context.Context, inputPath string) bool {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-select_streams", "a",
		"-show_entries", "stream=codec_type",
		"-of", "csv=p=0",
		inputPath,
	)
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(output)) != ""
}

func buildAudioExtractArgs(inputPath, outputPath string) []string {
	args := append(globalThreads(), inputThreads()...)
	return append(args,
		"-i", inputPath,
		"-ar", "16000",
		"-ac", "1",
		"-c:a", "pcm_s16le",
		"-y",
		outputPath,
	)
}

// See transcodeToMP4 for why this is a var.
var extractAudioAt = func(ctx context.Context, inputPath, outputPath string) error {
	if !hasAudioStream(ctx, inputPath) {
		// hasAudioStream collapses the probe's error into a bool, so a cancelled
		// context is indistinguishable from a silent input at this level. Report
		// the cancellation, which is the more useful of the two.
		if err := ctx.Err(); err != nil {
			return err
		}
		return errNoAudio
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", buildAudioExtractArgs(inputPath, outputPath)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg audio extraction: %w: %s", err, string(output))
	}
	return nil
}

func formatVTTTimestamp(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	totalMillis := int64(seconds*1000 + 0.5)
	h := totalMillis / 3_600_000
	rem := totalMillis % 3_600_000
	m := rem / 60_000
	rem %= 60_000
	s := rem / 1000
	ms := rem % 1000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
}

func segmentsToVTT(segments []TranscriptSegment) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, seg := range segments {
		b.WriteString(formatVTTTimestamp(seg.Start))
		b.WriteString(" --> ")
		b.WriteString(formatVTTTimestamp(seg.End))
		b.WriteString("\n")
		if seg.Speaker != "" {
			b.WriteString("<v ")
			b.WriteString(seg.Speaker)
			b.WriteString(">")
		}
		b.WriteString(seg.Text)
		b.WriteString("\n\n")
	}
	return b.String()
}

func processTranscription(workerCtx context.Context, db database.DBTX, storage ObjectStorage, transcriber Transcriber, videoID, fileKey string, version int, startedAt time.Time, userID, shareToken, language string, aiEnabled bool) {
	// Use the worker context so even a timed-out job can release its own claim.
	finish := func(status string) {
		if _, err := db.Exec(workerCtx,
			`UPDATE videos SET transcript_status = $4, transcript_started_at = NULL, updated_at = now()
			 WHERE id = $1 AND media_version = $2 AND transcript_started_at = $3
			   AND transcript_status = 'processing' AND status != 'deleted'`,
			videoID, version, startedAt, status,
		); err != nil {
			slog.Error("transcribe: failed to update status", "video_id", videoID, "status", status, "error", err)
		}
	}
	if !isTranscriptionAvailable(transcriber) {
		slog.Warn("transcribe: transcription not available, marking as failed", "video_id", videoID)
		finish("failed")
		return
	}

	slog.Info("transcribe: starting", "video_id", videoID, "language", language, "provider", transcriber.Name())

	ctx, cancel := context.WithTimeout(workerCtx, transcriptionJobTimeout)
	defer cancel()

	tmpVideo, err := os.CreateTemp("", "sendrec-transcribe-*.webm")
	if err != nil {
		slog.Error("transcribe: failed to create temp video file", "error", err)
		finish("failed")
		return
	}
	tmpVideoPath := tmpVideo.Name()
	_ = tmpVideo.Close()
	defer func() { _ = os.Remove(tmpVideoPath) }()

	if err := storage.DownloadToFile(ctx, fileKey, tmpVideoPath); err != nil {
		slog.Error("transcribe: failed to download video", "video_id", videoID, "error", err)
		finish("failed")
		return
	}

	tmpAudio, err := os.CreateTemp("", "sendrec-transcribe-*.wav")
	if err != nil {
		slog.Error("transcribe: failed to create temp audio file", "error", err)
		finish("failed")
		return
	}
	tmpAudioPath := tmpAudio.Name()
	_ = tmpAudio.Close()
	defer func() { _ = os.Remove(tmpAudioPath) }()

	if err := extractAudioAt(ctx, tmpVideoPath, tmpAudioPath); err != nil {
		if errors.Is(err, errNoAudio) {
			slog.Info("transcribe: video has no audio stream", "video_id", videoID)
			finish("no_audio")
			return
		}
		slog.Error("transcribe: audio extraction failed", "video_id", videoID, "error", err)
		finish("failed")
		return
	}

	segments, err := transcriber.Transcribe(ctx, tmpAudioPath, language)
	if err != nil {
		if errors.Is(err, ErrNoAudio) {
			slog.Info("transcribe: provider reported no speech", "video_id", videoID)
			finish("no_audio")
			return
		}
		slog.Error("transcribe: provider failed", "video_id", videoID, "provider", transcriber.Name(), "error", err)
		finish("failed")
		return
	}

	transcriptKey := replacementFileKey(transcriptFileKey(userID, shareToken), ".vtt")
	tmpVTT, err := os.CreateTemp("", "sendrec-transcribe-*.vtt")
	if err != nil {
		slog.Error("transcribe: failed to create temp vtt file", "error", err)
		finish("failed")
		return
	}
	tmpVTTPath := tmpVTT.Name()
	defer func() { _ = os.Remove(tmpVTTPath) }()
	if _, err := tmpVTT.WriteString(segmentsToVTT(segments)); err != nil {
		_ = tmpVTT.Close()
		slog.Error("transcribe: failed to write VTT", "video_id", videoID, "error", err)
		finish("failed")
		return
	}
	_ = tmpVTT.Close()
	segmentsJSON, err := json.Marshal(segments)
	if err != nil {
		slog.Error("transcribe: failed to marshal segments", "video_id", videoID, "error", err)
		finish("failed")
		return
	}

	// Published only while the video is live and its content unchanged;
	// anything else is reclaimed by the sweep. #325, #327.
	if err := recordReplacementAttempt(ctx, db, transcriptKey); err != nil {
		slog.Error("transcribe: failed to record upload", "video_id", videoID, "error", err)
		finish("failed")
		return
	}
	if err := storage.UploadFile(ctx, transcriptKey, tmpVTTPath, "text/vtt"); err != nil {
		slog.Error("transcribe: failed to upload VTT", "video_id", videoID, "error", err)
		discardReplacement(ctx, db, transcriptKey)
		finish("failed")
		return
	}

	published, err := publishUpload(ctx, db, "transcript_key",
		`UPDATE videos SET transcript_key = $2, transcript_json = $3, transcript_status = 'ready', transcript_started_at = NULL,
		     `+clearCaptionDerivedFields+`, summary_status = CASE WHEN $6 THEN 'pending' ELSE 'none' END, updated_at = now()
		 WHERE id = $1 AND media_version = $4 AND transcript_started_at = $5
		   AND transcript_status = 'processing' AND status != 'deleted'`,
		videoID, transcriptKey, string(segmentsJSON), version, startedAt, aiEnabled)
	if err != nil {
		slog.Error("transcribe: failed to update transcript data", "video_id", videoID, "error", err)
		finish("failed")
		return
	}
	if !published {
		slog.Info("transcribe: job superseded, discarding", "video_id", videoID)
		discardReplacement(ctx, db, transcriptKey)
		return
	}

	slog.Info("transcribe: completed", "video_id", videoID, "segments", len(segments))
}
