package video

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The send limit and single use of a code live in SQL, so these run against a
// real database. They skip when TEST_DATABASE_URL is unset.
func seedGatedVideo(t *testing.T, pool *pgxpool.Pool, userID string, orgID *string, token string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DELETE FROM viewer_email_codes WHERE share_token = $1`, token); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM videos WHERE share_token = $1`, token); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO videos (user_id, organization_id, title, file_key, share_token, content_type, status, email_gate_enabled)
		 VALUES ($1, $2, 'v', $3 || '/file.mp4', $3, 'video/mp4', 'ready', true)`, userID, orgID, token,
	); err != nil {
		t.Fatalf("insert video: %v", err)
	}
}

func dbCodeHandler(pool *pgxpool.Pool, sender *fakeCodeSender) *Handler {
	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	h.SetViewerCodeSender(sender)
	return h
}

func TestViewerCode_DB_SendLimitAndSingleUse(t *testing.T) {
	pool := brandingTestDB(t)
	userID, _ := seedUserAndOrg(t, pool)
	if _, err := pool.Exec(context.Background(), `UPDATE users SET verify_viewer_emails = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	seedGatedVideo(t, pool, userID, nil, gateToken)
	sender := &fakeCodeSender{hasBackend: true}
	h := dbCodeHandler(pool, sender)

	for i := 1; i <= 3; i++ {
		if rec := postVideoIdentify(h, "Alice@example.com"); rec.Code != http.StatusAccepted {
			t.Fatalf("send %d: expected 202, got %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	// A different case is the same address.
	if rec := postVideoIdentify(h, "alice@EXAMPLE.com"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th send in the hour: expected 429, got %d: %s", rec.Code, rec.Body.String())
	}

	sent, _ := sender.last()
	if rec := postVideoConfirm(h, "Alice@example.com", sent.code); rec.Code != http.StatusOK {
		t.Fatalf("confirm: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postVideoConfirm(h, "Alice@example.com", sent.code); rec.Code != http.StatusBadRequest {
		t.Fatalf("reused code: expected 400, got %d", rec.Code)
	}

	var viewers int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM video_viewers vv JOIN videos v ON v.id = vv.video_id WHERE v.share_token = $1`, gateToken,
	).Scan(&viewers); err != nil || viewers != 1 {
		t.Fatalf("expected one verified viewer row, got %d (%v)", viewers, err)
	}

	// Confirming doesn't refill the hour's budget; the hour passing does.
	if rec := postVideoIdentify(h, "Alice@example.com"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("send after confirm: expected 429, got %d", rec.Code)
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE viewer_email_codes SET window_started_at = now() - interval '61 minutes' WHERE share_token = $1`, gateToken,
	); err != nil {
		t.Fatal(err)
	}
	if rec := postVideoIdentify(h, "Alice@example.com"); rec.Code != http.StatusAccepted {
		t.Fatalf("send after the hour: expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestViewerCode_DB_GuessLimit(t *testing.T) {
	pool := brandingTestDB(t)
	userID, _ := seedUserAndOrg(t, pool)
	if _, err := pool.Exec(context.Background(), `UPDATE users SET verify_viewer_emails = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	seedGatedVideo(t, pool, userID, nil, gateToken)
	sender := &fakeCodeSender{hasBackend: true}
	h := dbCodeHandler(pool, sender)

	if rec := postVideoIdentify(h, "bob@example.com"); rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	sent, _ := sender.last()
	wrong := "000000"
	if sent.code == wrong {
		wrong = "111111"
	}
	for i := 0; i < maxCodeAttempts; i++ {
		postVideoConfirm(h, "bob@example.com", wrong)
	}
	if rec := postVideoConfirm(h, "bob@example.com", sent.code); rec.Code != http.StatusBadRequest {
		t.Fatalf("right code after %d wrong tries: expected 400, got %d", maxCodeAttempts, rec.Code)
	}
}

func TestViewerCode_DB_WorkspaceSettingDecidesLegacyCookies(t *testing.T) {
	pool := brandingTestDB(t)
	userID, orgID := seedUserAndOrg(t, pool)
	ctx := context.Background()
	// The uploader verifies personally, but the org doesn't: the org's setting wins.
	if _, err := pool.Exec(ctx, `UPDATE users SET verify_viewer_emails = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE organizations SET verify_viewer_emails = false WHERE id = $1`, orgID); err != nil {
		t.Fatal(err)
	}
	seedGatedVideo(t, pool, userID, &orgID, gateToken)
	h := dbCodeHandler(pool, &fakeCodeSender{hasBackend: true})
	legacy := signEmailGateCookie(testHMACSecret, gateToken, "alice@example.com")

	if _, ok := h.emailGateAccess(gateRequest(legacy), gateToken); !ok {
		t.Fatal("org video in a non-verifying org should accept an unverified cookie")
	}
	if _, err := pool.Exec(ctx, `UPDATE organizations SET verify_viewer_emails = true WHERE id = $1`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.emailGateAccess(gateRequest(legacy), gateToken); ok {
		t.Fatal("once the org verifies, an unverified cookie must not pass")
	}
	verified := signVerifiedEmailGateCookie(testHMACSecret, gateToken, "alice@example.com", time.Now().Add(time.Hour))
	if _, ok := h.emailGateAccess(gateRequest(verified), gateToken); !ok {
		t.Fatal("a verified cookie should pass")
	}
}

func TestViewerCode_DB_DailyCapWaitsForInFlightSend(t *testing.T) {
	pool := brandingTestDB(t)
	userID, _ := seedUserAndOrg(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE users SET verify_viewer_emails = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	seedGatedVideo(t, pool, userID, nil, gateToken)
	if _, err := pool.Exec(ctx,
		`INSERT INTO viewer_email_codes (share_token, email, code_hash, expires_at)
		 SELECT $1, 'seed' || g || '@example.com', 'x', now() FROM generate_series(1, $2) g`,
		gateToken, maxCodeAddressesPerLinkPerDay-1,
	); err != nil {
		t.Fatal(err)
	}

	// Another send for this link is mid-transaction and takes the last slot.
	inFlight, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inFlight.Rollback(ctx) }()
	if _, err := inFlight.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "viewer-code:"+gateToken); err != nil {
		t.Fatal(err)
	}
	if _, err := inFlight.Exec(ctx,
		`INSERT INTO viewer_email_codes (share_token, email, code_hash, expires_at) VALUES ($1, 'first@example.com', 'x', now())`,
		gateToken,
	); err != nil {
		t.Fatal(err)
	}

	h := dbCodeHandler(pool, &fakeCodeSender{hasBackend: true})
	done := make(chan int, 1)
	go func() { done <- postVideoIdentify(h, "second@example.com").Code }()
	time.Sleep(200 * time.Millisecond)
	if err := inFlight.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusTooManyRequests {
		t.Fatalf("expected the second send to wait and hit the daily cap, got %d", code)
	}
}

func TestViewerCode_DB_UsedCodeStaysUsedForAnEarlierRequest(t *testing.T) {
	pool := brandingTestDB(t)
	userID, _ := seedUserAndOrg(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE users SET verify_viewer_emails = true WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	seedGatedVideo(t, pool, userID, nil, gateToken)
	sender := &fakeCodeSender{hasBackend: true}
	h := dbCodeHandler(pool, sender)
	if rec := postVideoIdentify(h, "alice@example.com"); rec.Code != http.StatusAccepted {
		t.Fatalf("identify: %d %s", rec.Code, rec.Body.String())
	}
	sent, _ := sender.last()

	// A second confirm whose transaction began first: now() is fixed when a
	// transaction starts, so it reads an earlier clock than the confirm that wins.
	earlier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = earlier.Rollback(ctx) }()
	if _, err := earlier.Exec(ctx, `SELECT now()`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	if rec := postVideoConfirm(h, "alice@example.com", sent.code); rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body.String())
	}
	tag, err := earlier.Exec(ctx, useViewerCodeSQL, gateToken, "alice@example.com",
		viewerCodeHash(testHMACSecret, gateToken, "alice@example.com", sent.code))
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 0 {
		t.Fatal("a code already used was accepted again by a request that started earlier")
	}
}
