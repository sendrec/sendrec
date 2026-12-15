package video

import (
	"context"
	"testing"
)

// The owner reads the warning and raises the retention period to keep the
// videos, so the old warning must not delete them.
func TestRetentionDB_LongerPeriodKeepsWarnedVideos(t *testing.T) {
	pool := accountDB(t)
	ctx := context.Background()
	owner := mustID(t, pool, `INSERT INTO users (email, password, name, retention_days) VALUES ($1, 'x', 'Owner', 30) RETURNING id`, uniqueName(t)+"@example.com")
	video := seedVideo(t, pool, owner, nil, uniqueName(t))
	mustExec(t, pool, `UPDATE videos SET created_at = now() - interval '31 days', retention_warned_at = now() - interval '8 days' WHERE id = $1`, video)

	mustExec(t, pool, `UPDATE users SET retention_days = 365 WHERE id = $1`, owner)
	processRetentionDeletions(ctx, pool)
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND status = 'ready'`, video) {
		t.Fatal("deleted a 31-day-old video under a 365-day period")
	}

	// Its warning is void, so the video gets a new one before it ever goes.
	clearCancelledRetentionWarnings(ctx, pool)
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND retention_warned_at IS NULL`, video) {
		t.Fatal("kept a warning that announced the old period")
	}
}

func TestRetentionDB_DeletesWarnedVideosPastTheirPeriod(t *testing.T) {
	pool := accountDB(t)
	ctx := context.Background()
	owner := mustID(t, pool, `INSERT INTO users (email, password, name, retention_days) VALUES ($1, 'x', 'Owner', 30) RETURNING id`, uniqueName(t)+"@example.com")
	due := seedVideo(t, pool, owner, nil, uniqueName(t))
	mustExec(t, pool, `UPDATE videos SET created_at = now() - interval '31 days', retention_warned_at = now() - interval '8 days' WHERE id = $1`, due)
	warned := seedVideo(t, pool, owner, nil, uniqueName(t))
	mustExec(t, pool, `UPDATE videos SET created_at = now() - interval '24 days', retention_warned_at = now() - interval '1 day' WHERE id = $1`, warned)

	clearCancelledRetentionWarnings(ctx, pool)
	processRetentionDeletions(ctx, pool)

	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND status = 'deleted'`, due) {
		t.Error("a warned video past its period was kept")
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND status = 'ready' AND retention_warned_at IS NOT NULL`, warned) {
		t.Error("a current warning was cleared or its video deleted early")
	}
}
