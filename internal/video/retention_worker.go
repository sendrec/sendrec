package video

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/sendrec/sendrec/internal/database"
	"github.com/sendrec/sendrec/internal/email"
)

// RetentionSender sends retention warning emails.
type RetentionSender interface {
	SendRetentionWarning(ctx context.Context, toEmail string, videos []email.RetentionVideoSummary, expiryDate string) error
}

func processRetentionWarnings(ctx context.Context, db database.DBTX, sender RetentionSender, baseURL string) {
	rows, err := db.Query(ctx,
		`SELECT v.id, v.title, v.share_token, u.email,
		        COALESCE(o.retention_days, u.retention_days) AS retention_days
		 FROM videos v
		 JOIN users u ON u.id = v.user_id
		 LEFT JOIN organizations o ON o.id = v.organization_id
		 WHERE v.status = 'ready'
		   AND v.pinned = false
		   AND v.retention_warned_at IS NULL
		   AND COALESCE(o.retention_days, u.retention_days) > 0
		   AND v.created_at < now() - make_interval(days => COALESCE(o.retention_days, u.retention_days) - 7)
		 LIMIT 100`)
	if err != nil {
		slog.Error("retention-worker: warnings query failed", "error", err)
		return
	}
	defer rows.Close()

	type videoEntry struct {
		id         string
		title      string
		shareToken string
		days       int
	}

	grouped := make(map[string][]videoEntry)
	retentionDays := make(map[string]int)

	for rows.Next() {
		var id, title, shareToken, userEmail string
		var days int
		if err := rows.Scan(&id, &title, &shareToken, &userEmail, &days); err != nil {
			slog.Error("retention-worker: warnings scan failed", "error", err)
			continue
		}
		grouped[userEmail] = append(grouped[userEmail], videoEntry{
			id:         id,
			title:      title,
			shareToken: shareToken,
			days:       days,
		})
		retentionDays[userEmail] = days
	}
	if err := rows.Err(); err != nil {
		slog.Error("retention-worker: warnings row iteration error", "error", err)
	}

	warned := 0
	for userEmail, entries := range grouped {
		videos := make([]email.RetentionVideoSummary, len(entries))
		var videoIDs []string
		for i, e := range entries {
			videos[i] = email.RetentionVideoSummary{
				Title:    e.title,
				WatchURL: fmt.Sprintf("%s/watch/%s", baseURL, e.shareToken),
			}
			videoIDs = append(videoIDs, e.id)
		}

		expiryDate := time.Now().AddDate(0, 0, 7).Format("2006-01-02")

		if err := sender.SendRetentionWarning(ctx, userEmail, videos, expiryDate); err != nil {
			slog.Error("retention-worker: send warning failed", "email", userEmail, "error", err)
			continue
		}

		if _, err := db.Exec(ctx,
			"UPDATE videos SET retention_warned_at = now() WHERE id = ANY($1)",
			videoIDs,
		); err != nil {
			slog.Error("retention-worker: mark warned failed", "email", userEmail, "error", err)
		}
		warned += len(entries)
	}

	if warned > 0 {
		slog.Info("retention-worker: sent warning emails", "videos_warned", warned)
	}
}

func processRetentionDeletions(ctx context.Context, db database.DBTX) {
	rows, err := db.Query(ctx,
		// Re-checks the current setting: a warning sent under an old one does
		// not license a deletion after the owner turned retention off or
		// raised the period.
		`SELECT v.id FROM videos v
		 JOIN users u ON u.id = v.user_id
		 LEFT JOIN organizations o ON o.id = v.organization_id
		 WHERE v.retention_warned_at IS NOT NULL
		   AND v.retention_warned_at < now() - interval '7 days'
		   AND v.status = 'ready'
		   AND v.pinned = false
		   AND COALESCE(o.retention_days, u.retention_days) > 0
		   AND v.created_at < now() - make_interval(days => COALESCE(o.retention_days, u.retention_days))
		 LIMIT 100`)
	if err != nil {
		slog.Error("retention-worker: deletions query failed", "error", err)
		return
	}
	defer rows.Close()

	var videoIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			slog.Error("retention-worker: deletions scan failed", "error", err)
			continue
		}
		videoIDs = append(videoIDs, id)
	}
	if err := rows.Err(); err != nil {
		slog.Error("retention-worker: deletions row iteration error", "error", err)
	}

	if len(videoIDs) == 0 {
		return
	}

	if _, err := db.Exec(ctx,
		"DELETE FROM playlist_videos WHERE video_id = ANY($1)",
		videoIDs,
	); err != nil {
		slog.Error("retention-worker: remove from playlists failed", "error", err)
	}

	result, err := db.Exec(ctx,
		"UPDATE videos SET status = 'deleted' WHERE id = ANY($1)",
		videoIDs,
	)
	if err != nil {
		slog.Error("retention-worker: soft delete failed", "error", err)
		return
	}

	slog.Info("retention-worker: soft-deleted expired videos", "count", result.RowsAffected())
}

// clearCancelledRetentionWarnings voids the warning on videos that would not be
// warned about under the current setting, because retention was turned off or
// its period raised. A warning announces one retention period; kept past a
// change, it let retention delete the video later with no new notice.
func clearCancelledRetentionWarnings(ctx context.Context, db database.DBTX) {
	tag, err := db.Exec(ctx,
		`UPDATE videos v SET retention_warned_at = NULL
		 FROM videos w
		 JOIN users u ON u.id = w.user_id
		 LEFT JOIN organizations o ON o.id = w.organization_id
		 WHERE w.id = v.id
		   AND v.retention_warned_at IS NOT NULL
		   AND (COALESCE(o.retention_days, u.retention_days) = 0
		        OR v.created_at >= now() - make_interval(days => COALESCE(o.retention_days, u.retention_days) - 7))`)
	if err != nil {
		slog.Error("retention-worker: clearing cancelled warnings failed", "error", err)
		return
	}
	if n := tag.RowsAffected(); n > 0 {
		slog.Info("retention-worker: cleared warnings that no longer apply", "count", n)
	}
}

// StartRetentionWorker runs the data retention worker on a daily ticker.
func StartRetentionWorker(ctx context.Context, db database.DBTX, sender RetentionSender, baseURL string) {
	if sender == nil {
		return
	}
	go func() {
		slog.Info("retention-worker: started")

		clearCancelledRetentionWarnings(ctx, db)
		processRetentionWarnings(ctx, db, sender, baseURL)
		processRetentionDeletions(ctx, db)

		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				slog.Info("retention-worker: shutting down")
				return
			case <-ticker.C:
				clearCancelledRetentionWarnings(ctx, db)
				processRetentionWarnings(ctx, db, sender, baseURL)
				processRetentionDeletions(ctx, db)
			}
		}
	}()
}
