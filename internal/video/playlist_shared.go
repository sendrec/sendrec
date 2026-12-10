package video

import (
	"log/slog"
	"net/http"
	"time"
)

// loadPlaylistVideos lists a playlist's videos with media URLs. A video whose
// own email gate asks for a code is listed locked, without media, unless this
// browser already verified for it: the playlist must not be a way around it.
func (h *Handler) loadPlaylistVideos(r *http.Request, playlistID string) ([]playlistWatchVideoItem, error) {
	ctx := r.Context()
	rows, err := h.db.Query(ctx,
		`SELECT v.id, v.title, v.duration, v.share_token, v.content_type, v.file_key,
		        v.thumbnail_key,
		        v.email_gate_enabled AND COALESCE(o.verify_viewer_emails, u.verify_viewer_emails) AS needs_code
		 FROM playlist_videos pv
		 JOIN videos v ON v.id = pv.video_id AND v.status IN ('ready', 'processing')
		 JOIN users u ON u.id = v.user_id
		 LEFT JOIN organizations o ON o.id = v.organization_id
		 WHERE pv.playlist_id = $1
		 ORDER BY pv.position, v.created_at`,
		playlistID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]playlistWatchVideoItem, 0)
	for rows.Next() {
		var id, videoTitle, videoShareToken, contentType, fileKey string
		var duration int
		var thumbnailKey *string
		var needsCode bool

		if err := rows.Scan(&id, &videoTitle, &duration, &videoShareToken, &contentType, &fileKey, &thumbnailKey, &needsCode); err != nil {
			return nil, err
		}

		if needsCode && !h.hasVerifiedGateCookie(r, videoShareToken) {
			items = append(items, playlistWatchVideoItem{
				ID: id, Title: videoTitle, Duration: duration, ShareToken: videoShareToken,
				ContentType: contentType, Locked: true,
			})
			continue
		}

		videoURL, err := h.storage.GenerateDownloadURL(ctx, fileKey, 1*time.Hour)
		if err != nil {
			slog.Error("playlist: failed to generate video URL", "video_id", id, "error", err)
			continue
		}

		item := playlistWatchVideoItem{
			ID:          id,
			Title:       videoTitle,
			Duration:    duration,
			ShareToken:  videoShareToken,
			VideoURL:    videoURL,
			ContentType: contentType,
		}

		if thumbnailKey != nil {
			thumbURL, err := h.storage.GenerateDownloadURL(ctx, *thumbnailKey, 1*time.Hour)
			if err == nil {
				item.ThumbnailURL = thumbURL
			}
		}

		items = append(items, item)
	}

	return items, nil
}
