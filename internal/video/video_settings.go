package video

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/languages"
)

type setTranscriptHiddenRequest struct {
	TranscriptHidden *bool `json:"transcriptHidden"`
}

type setDownloadEnabledRequest struct {
	DownloadEnabled bool `json:"downloadEnabled"`
}

type setEmailGateRequest struct {
	Enabled bool `json:"enabled"`
}

type setLinkExpiryRequest struct {
	NeverExpires bool `json:"neverExpires"`
	// Cuts the link off now; Extend or Remove expiry brings it back. #280.
	ExpireNow bool `json:"expireNow"`
}

type setCTARequest struct {
	Text *string `json:"text"`
	URL  *string `json:"url"`
}

type setPasswordRequest struct {
	Password string `json:"password"`
}

type retranscribeRequest struct {
	Language string `json:"language"`
}

func (h *Handler) SetDownloadEnabled(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setDownloadEnabledRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	where, args := orgRowFilter(r.Context(), videoID, []any{req.DownloadEnabled}, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET download_enabled = $1 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not update download setting")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// SetTranscriptHidden hides the transcript, and everything derived from it, from
// the public pages. Nothing is deleted, so it can be shown again.
func (h *Handler) SetTranscriptHidden(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setTranscriptHiddenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TranscriptHidden == nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	where, args := orgRowFilter(r.Context(), videoID, []any{*req.TranscriptHidden}, "AND status != 'deleted'")
	var userID, shareToken string
	var transcriptKey *string
	var segmentsJSON []byte
	err := h.db.QueryRow(r.Context(),
		`UPDATE videos SET transcript_hidden = $1 WHERE `+where+`
		 RETURNING user_id, share_token, transcript_key, transcript_json`, args...,
	).Scan(&userID, &shareToken, &transcriptKey, &segmentsJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not update transcript visibility")
		return
	}

	// The video is hidden either way. If this fails, links already handed out
	// run to their one-hour expiry.
	if *req.TranscriptHidden && transcriptKey != nil {
		if err := h.revokeTranscriptLinks(r.Context(), videoID, userID, shareToken, *transcriptKey, segmentsJSON); err != nil {
			slog.Error("transcript-hidden: could not revoke issued subtitle links", "video_id", videoID, "error", err)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// revokeTranscriptLinks moves the subtitles to a new key and deletes the old
// object. A presigned URL can't be withdrawn, only left with nothing to serve.
func (h *Handler) revokeTranscriptLinks(ctx context.Context, videoID, userID, shareToken, oldKey string, segmentsJSON []byte) error {
	// A client that disconnects must not leave the old links working.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	var segments []TranscriptSegment
	if err := json.Unmarshal(segmentsJSON, &segments); err != nil {
		return err
	}
	newKey := replacementFileKey(transcriptFileKey(userID, shareToken), ".vtt")
	if err := recordReplacementAttempt(ctx, h.db, newKey); err != nil {
		return err
	}
	if err := h.uploadTranscriptVTT(ctx, newKey, segmentsToVTT(segments)); err != nil {
		discardReplacement(ctx, h.db, newKey)
		return err
	}
	// Running AI jobs only save against the key they started from, so they are
	// queued again instead of waiting to be found stuck.
	published, err := publishUpload(ctx, h.db, "transcript_key",
		`UPDATE videos SET transcript_key = $2,
		     summary_status = CASE WHEN summary_status = 'processing' THEN 'pending' ELSE summary_status END,
		     document_status = CASE WHEN document_status = 'processing' THEN 'pending' ELSE document_status END
		 WHERE id = $1 AND transcript_key = $3 AND status != 'deleted'`,
		videoID, newKey, oldKey)
	if err != nil {
		discardReplacement(ctx, h.db, newKey)
		return err
	}
	if !published {
		discardReplacement(ctx, h.db, newKey)
	}
	// No video uses the old key now. The record lets the sweep retry a failed delete.
	discardReplacement(ctx, h.db, oldKey)
	return h.storage.DeleteObject(ctx, oldKey)
}

func (h *Handler) SetEmailGate(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setEmailGateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	where, args := orgRowFilter(r.Context(), videoID, []any{req.Enabled}, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET email_gate_enabled = $1 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not update email gate setting")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) SetLinkExpiry(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setLinkExpiryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	var query string
	switch {
	case req.ExpireNow:
		query = `UPDATE videos SET share_expires_at = now(), updated_at = now() WHERE ` + where
	case req.NeverExpires:
		query = `UPDATE videos SET share_expires_at = NULL, updated_at = now() WHERE ` + where
	default:
		query = `UPDATE videos SET share_expires_at = now() + INTERVAL '7 days', updated_at = now() WHERE ` + where
	}

	tag, err := h.db.Exec(r.Context(), query, args...)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not update link expiry")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) SetCTA(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setCTARequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Text != nil && req.URL != nil {
		if len(*req.Text) > 100 {
			httputil.WriteError(w, http.StatusBadRequest, "CTA text must be 100 characters or less")
			return
		}
		if len(*req.URL) > 2000 {
			httputil.WriteError(w, http.StatusBadRequest, "CTA URL must be 2000 characters or less")
			return
		}
		if !strings.HasPrefix(*req.URL, "http://") && !strings.HasPrefix(*req.URL, "https://") {
			httputil.WriteError(w, http.StatusBadRequest, "CTA URL must start with http:// or https://")
			return
		}
	}

	where, args := orgRowFilter(r.Context(), videoID, []any{req.Text, req.URL}, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET cta_text = $1, cta_url = $2 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not update CTA")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) SetPassword(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	var req setPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if len(req.Password) > 128 {
		httputil.WriteError(w, http.StatusBadRequest, "password is too long")
		return
	}

	if req.Password == "" {
		where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
		tag, err := h.db.Exec(r.Context(),
			`UPDATE videos SET share_password = NULL, updated_at = now() WHERE `+where, args...,
		)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update password")
			return
		}
		if tag.RowsAffected() == 0 {
			httputil.WriteError(w, http.StatusNotFound, "video not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	hash, err := hashSharePassword(req.Password)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	where, args := orgRowFilter(r.Context(), videoID, []any{hash}, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET share_password = $1, updated_at = now() WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update password")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) Retranscribe(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	// Nothing could run the job: accepting it left the status at "none" for good.
	if !isTranscriptionEnabled() {
		httputil.WriteError(w, http.StatusConflict, "transcription is not enabled on this server")
		return
	}

	var req retranscribeRequest
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}

	if req.Language != "" && !languages.IsValidTranscriptionLanguage(req.Language) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid transcription language")
		return
	}
	where, args := orgRowFilter(r.Context(), videoID, []any{req.Language}, "AND status = 'ready'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET transcript_status = 'pending', updated_at = now(),
		     transcription_language = COALESCE(NULLIF($1, ''), transcription_language)
		 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to enqueue transcription")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

func (h *Handler) Extend(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	var shareExpiresAt *time.Time
	err := h.db.QueryRow(r.Context(),
		`SELECT share_expires_at FROM videos WHERE `+where, args...,
	).Scan(&shareExpiresAt)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	if shareExpiresAt == nil {
		httputil.WriteError(w, http.StatusBadRequest, "link does not expire")
		return
	}

	_, updateArgs := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET share_expires_at = share_expires_at + INTERVAL '7 days', updated_at = now()
		 WHERE `+where, updateArgs...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to extend share link")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) Summarize(w http.ResponseWriter, r *http.Request) {
	if !h.aiEnabled {
		httputil.WriteError(w, http.StatusForbidden, "AI summaries not enabled")
		return
	}

	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted' AND transcript_status = 'ready'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET summary_status = 'pending', summary = NULL, chapters = NULL, updated_at = now()
		 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not enqueue summary")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found or transcript not ready")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) GenerateDocument(w http.ResponseWriter, r *http.Request) {
	if !h.aiEnabled {
		httputil.WriteError(w, http.StatusForbidden, "AI features not enabled")
		return
	}

	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted' AND transcript_status = 'ready'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET document_status = 'pending', document = NULL, updated_at = now()
		 WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not enqueue document generation")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found or transcript not ready")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) TogglePin(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")
	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")

	var pinned bool
	err := h.db.QueryRow(r.Context(),
		"UPDATE videos SET pinned = NOT pinned, updated_at = now() WHERE "+where+" RETURNING pinned", args...,
	).Scan(&pinned)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]bool{"pinned": pinned})
}

func (h *Handler) DismissTitle(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")
	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status != 'deleted'")
	tag, err := h.db.Exec(r.Context(),
		`UPDATE videos SET suggested_title = NULL, updated_at = now() WHERE `+where, args...,
	)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to dismiss title")
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const MaxTranscriptUploadBytes = 5 << 20 // 5 MB

func (h *Handler) UploadTranscript(w http.ResponseWriter, r *http.Request) {
	videoID := chi.URLParam(r, "id")

	where, args := orgRowFilter(r.Context(), videoID, nil, "AND status = 'ready'")
	var userID, shareToken string
	var version int
	if err := h.db.QueryRow(r.Context(),
		`SELECT user_id, share_token, media_version FROM videos WHERE `+where, args...,
	).Scan(&userID, &shareToken, &version); err != nil {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxTranscriptUploadBytes+1024)
	file, _, err := r.FormFile("file")
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "transcript file too large")
			return
		}
		httputil.WriteError(w, http.StatusBadRequest, "missing transcript file")
		return
	}
	defer func() { _ = file.Close() }()

	raw, err := io.ReadAll(io.LimitReader(file, MaxTranscriptUploadBytes+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "could not read file")
		return
	}
	if len(raw) > MaxTranscriptUploadBytes {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "transcript file too large")
		return
	}

	segments, err := parseVTT(raw)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid WebVTT file")
		return
	}
	segments = mergeSegments(segments)

	segmentsJSON, err := json.Marshal(segments)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not encode transcript")
		return
	}

	// Under a key of its own and only for the content it was written for, like
	// a generated transcript. #327.
	transcriptKey := replacementFileKey(transcriptFileKey(userID, shareToken), ".vtt")
	if err := recordReplacementAttempt(r.Context(), h.db, transcriptKey); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "could not store transcript")
		return
	}
	if err := h.uploadTranscriptVTT(r.Context(), transcriptKey, segmentsToVTT(segments)); err != nil {
		discardReplacement(r.Context(), h.db, transcriptKey)
		httputil.WriteError(w, http.StatusInternalServerError, "could not store transcript")
		return
	}

	// The caller's scope is checked again in the publishing statement: the
	// video may have been transferred while the transcript was uploading.
	scope, scopeArgs := orgRowFilter(r.Context(), videoID, []any{videoID, transcriptKey, string(segmentsJSON), version}, "")
	published, err := publishUpload(r.Context(), h.db, "transcript_key",
		`UPDATE videos SET transcript_key = $2, transcript_json = $3, transcript_status = 'ready', transcript_started_at = NULL,
		     `+clearCaptionDerivedFields+`, summary_status = 'none', updated_at = now()
		 WHERE id = $1 AND `+scope+` AND media_version = $4 AND status != 'deleted'`,
		scopeArgs...)
	if err != nil {
		discardReplacement(r.Context(), h.db, transcriptKey)
		httputil.WriteError(w, http.StatusInternalServerError, "could not update transcript")
		return
	}
	if !published {
		discardReplacement(r.Context(), h.db, transcriptKey)
		httputil.WriteError(w, http.StatusConflict, "the video changed while the transcript was uploading")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{"segments": segments})
}

// uploadTranscriptVTT writes the VTT to a temp file and uploads it, mirroring
// how processTranscription and trim store artifacts (ObjectStorage exposes
// only UploadFile, not a bytes upload).
func (h *Handler) uploadTranscriptVTT(ctx context.Context, key, vtt string) error {
	tmp, err := os.CreateTemp("", "sendrec-upload-vtt-*.vtt")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.WriteString(vtt); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return h.storage.UploadFile(ctx, key, tmpPath, "text/vtt")
}
