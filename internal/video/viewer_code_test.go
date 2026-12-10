package video

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"
)

const gateToken = "validtoken1"

var gateVideoColumns = []string{"id", "email_gate_enabled", "share_password", "share_expires_at", "verify_viewer_emails"}

func gateVideoRow(gate, verify bool) *pgxmock.Rows {
	expires := time.Now().Add(24 * time.Hour)
	return pgxmock.NewRows(gateVideoColumns).AddRow("vid-1", gate, (*string)(nil), &expires, verify)
}

func expectGateVideo(mock pgxmock.PgxPoolIface, gate, verify bool) {
	mock.ExpectQuery(`SELECT v.id, v.email_gate_enabled, v.share_password, v.share_expires_at,\s+COALESCE\(o.verify_viewer_emails, u.verify_viewer_emails\)`).
		WithArgs(gateToken).
		WillReturnRows(gateVideoRow(gate, verify))
}

func postJSON(handler http.HandlerFunc, pattern, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := chi.NewRouter()
	r.Post(pattern, handler)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func postVideoIdentify(h *Handler, email string) *httptest.ResponseRecorder {
	return postJSON(h.IdentifyViewer, "/api/watch/{shareToken}/identify", "/api/watch/"+gateToken+"/identify", map[string]string{"email": email})
}

func postVideoConfirm(h *Handler, email, code string) *httptest.ResponseRecorder {
	return postJSON(h.ConfirmViewer, "/api/watch/{shareToken}/identify/confirm", "/api/watch/"+gateToken+"/identify/confirm", map[string]string{"email": email, "code": code})
}

func newCodeHandler(t *testing.T, sender *fakeCodeSender) (*Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mock.Close)
	h := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	h.SetViewerCodeSender(sender)
	return h, mock
}

func expectCodeIssued(mock pgxmock.PgxPoolIface, email string) {
	expectCodeIssuedFor(mock, gateToken, email)
}

func expectCodeLimitCheck(mock pgxmock.PgxPoolIface, token, email string, others int) {
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).
		WithArgs("viewer-code:" + token).
		WillReturnResult(pgxmock.NewResult("SELECT", 1))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM viewer_email_codes`).
		WithArgs(token, email).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(others))
}

func expectCodeIssuedFor(mock pgxmock.PgxPoolIface, token, email string) {
	expectCodeLimitCheck(mock, token, email, 0)
	mock.ExpectQuery(`INSERT INTO viewer_email_codes`).
		WithArgs(token, email, pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"sends"}).AddRow(1))
	mock.ExpectCommit()
}

func gateCookieFrom(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == emailGateCookieName(gateToken) {
			return c
		}
	}
	return nil
}

func TestIdentifyViewer_VerificationOn_SendsCodeAndSetsNoCookie(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGateVideo(mock, true, true)
	// The rate-limit key is the lowercased address.
	expectCodeIssued(mock, "alice@example.com")

	rec := postVideoIdentify(h, "Alice@Example.com")

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if gateCookieFrom(rec) != nil {
		t.Error("expected no gate cookie before the code is confirmed")
	}
	got, n := sender.last()
	if n != 1 || got.to != "Alice@Example.com" || len(got.code) != 6 {
		t.Errorf("expected one 6-digit code to the typed address, got %+v (%d sent)", got, n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestIdentifyViewer_VerificationOn_GateOffSendsNothing(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGateVideo(mock, false, true)

	rec := postVideoIdentify(h, "alice@example.com")

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, n := sender.last(); n != 0 {
		t.Error("expected no code for a video without an email gate")
	}
}

func TestIdentifyViewer_VerificationOn_HourlyLimit(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGateVideo(mock, true, true)
	expectCodeLimitCheck(mock, gateToken, "alice@example.com", 0)
	mock.ExpectQuery(`INSERT INTO viewer_email_codes`).
		WithArgs(gateToken, "alice@example.com", pgxmock.AnyArg()).
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectRollback()

	rec := postVideoIdentify(h, "alice@example.com")

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, n := sender.last(); n != 0 {
		t.Error("expected no code past the hourly limit")
	}
}

func TestIdentifyViewer_VerificationOn_DailyCapPerLink(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGateVideo(mock, true, true)
	expectCodeLimitCheck(mock, gateToken, "alice@example.com", maxCodeAddressesPerLinkPerDay)
	mock.ExpectRollback()

	rec := postVideoIdentify(h, "alice@example.com")

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestIdentifyViewer_VerificationOn_SendFailureKeepsGateClosed(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true, err: errors.New("smtp down")}
	h, mock := newCodeHandler(t, sender)
	expectGateVideo(mock, true, true)
	expectCodeIssued(mock, "alice@example.com")

	rec := postVideoIdentify(h, "alice@example.com")

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if gateCookieFrom(rec) != nil {
		t.Error("expected no gate cookie when the code could not be sent")
	}
}

func TestConfirmViewer_RightCodeSetsVerifiedCookieAndRecordsViewer(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	hash := viewerCodeHash(testHMACSecret, gateToken, "alice@example.com", "042917")
	expectGateVideo(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(gateToken, "alice@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"code_hash", "attempts"}).AddRow(hash, 1))
	mock.ExpectExec(`UPDATE viewer_email_codes SET expires_at = '-infinity'`).
		WithArgs(gateToken, "alice@example.com", hash).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	// A verified confirm moves an older unverified row to this browser.
	mock.ExpectExec(`INSERT INTO video_viewers .* ON CONFLICT \(video_id, email\) DO UPDATE SET viewer_hash = EXCLUDED.viewer_hash`).
		WithArgs("vid-1", "Alice@example.com", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := postVideoConfirm(h, "Alice@example.com", "042917")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	c := gateCookieFrom(rec)
	if c == nil {
		t.Fatal("expected a gate cookie")
	}
	if email, ok := verifyVerifiedEmailGateCookie(testHMACSecret, gateToken, c.Value, time.Now()); !ok || email != "Alice@example.com" {
		t.Errorf("expected a verified cookie for the address, got %q ok=%v", email, ok)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestConfirmViewer_WrongCode(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	hash := viewerCodeHash(testHMACSecret, gateToken, "alice@example.com", "042917")
	expectGateVideo(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(gateToken, "alice@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"code_hash", "attempts"}).AddRow(hash, 2))

	rec := postVideoConfirm(h, "alice@example.com", "111111")

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "isn't right") {
		t.Fatalf("expected 400 wrong code, got %d: %s", rec.Code, rec.Body.String())
	}
	if gateCookieFrom(rec) != nil {
		t.Error("expected no cookie for a wrong code")
	}
}

func TestConfirmViewer_LastWrongAttemptAsksForNewCode(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	hash := viewerCodeHash(testHMACSecret, gateToken, "alice@example.com", "042917")
	expectGateVideo(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(gateToken, "alice@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"code_hash", "attempts"}).AddRow(hash, maxCodeAttempts))

	rec := postVideoConfirm(h, "alice@example.com", "111111")

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "new code") {
		t.Fatalf("expected 400 asking for a new code, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestConfirmViewer_NoLiveCode(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	expectGateVideo(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(gateToken, "alice@example.com").
		WillReturnError(pgx.ErrNoRows)

	rec := postVideoConfirm(h, "alice@example.com", "042917")

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "new one") {
		t.Fatalf("expected 400 expired, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestConfirmViewer_ConcurrentConfirmLosesRace(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	hash := viewerCodeHash(testHMACSecret, gateToken, "alice@example.com", "042917")
	expectGateVideo(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(gateToken, "alice@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"code_hash", "attempts"}).AddRow(hash, 1))
	mock.ExpectExec(`UPDATE viewer_email_codes SET expires_at = '-infinity'`).
		WithArgs(gateToken, "alice@example.com", hash).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	rec := postVideoConfirm(h, "alice@example.com", "042917")

	if rec.Code != http.StatusBadRequest || gateCookieFrom(rec) != nil {
		t.Fatalf("expected the second confirm of one code to fail, got %d", rec.Code)
	}
}

func TestConfirmViewer_MalformedCodeSkipsDB(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	rec := postVideoConfirm(h, "alice@example.com", "12ab56")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestVerifiedEmailGateCookie(t *testing.T) {
	now := time.Now()
	v := signVerifiedEmailGateCookie(testHMACSecret, gateToken, "a|b@example.com", now.Add(time.Hour))
	if email, ok := verifyVerifiedEmailGateCookie(testHMACSecret, gateToken, v, now); !ok || email != "a|b@example.com" {
		t.Fatalf("expected round trip, got %q ok=%v", email, ok)
	}
	if _, ok := verifyVerifiedEmailGateCookie(testHMACSecret, gateToken, v, now.Add(2*time.Hour)); ok {
		t.Error("expected an expired cookie to fail")
	}
	if _, ok := verifyVerifiedEmailGateCookie(testHMACSecret, "othertoken1", v, now); ok {
		t.Error("expected a cookie for another link to fail")
	}
	legacy := signEmailGateCookie(testHMACSecret, gateToken, "alice@example.com")
	if _, ok := verifyVerifiedEmailGateCookie(testHMACSecret, gateToken, legacy, now); ok {
		t.Error("an unverified cookie must not pass as verified")
	}
	if _, ok := verifyEmailGateCookie(testHMACSecret, gateToken, v); ok {
		t.Error("a verified cookie must not parse as an unverified one")
	}
}

func gateRequest(cookieValue string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/watch/"+gateToken, nil)
	if cookieValue != "" {
		req.AddCookie(&http.Cookie{Name: emailGateCookieName(gateToken), Value: cookieValue})
	}
	return req
}

func TestEmailGateAccess(t *testing.T) {
	legacy := signEmailGateCookie(testHMACSecret, gateToken, "alice@example.com")
	verified := signVerifiedEmailGateCookie(testHMACSecret, gateToken, "alice@example.com", time.Now().Add(time.Hour))
	policy := `SELECT COALESCE\(\s+\(SELECT COALESCE\(o.verify_viewer_emails, u.verify_viewer_emails\) FROM videos v`

	cases := []struct {
		name   string
		cookie string
		expect func(pgxmock.PgxPoolIface)
		want   bool
	}{
		{"no cookie", "", func(pgxmock.PgxPoolIface) {}, false},
		{"verified cookie needs no lookup", verified, func(pgxmock.PgxPoolIface) {}, true},
		{"legacy cookie, verification off", legacy, func(m pgxmock.PgxPoolIface) {
			m.ExpectQuery(policy).WithArgs(gateToken).WillReturnRows(pgxmock.NewRows([]string{"v"}).AddRow(false))
		}, true},
		{"legacy cookie, verification on", legacy, func(m pgxmock.PgxPoolIface) {
			m.ExpectQuery(policy).WithArgs(gateToken).WillReturnRows(pgxmock.NewRows([]string{"v"}).AddRow(true))
		}, false},
		{"legacy cookie, lookup fails", legacy, func(m pgxmock.PgxPoolIface) {
			m.ExpectQuery(policy).WithArgs(gateToken).WillReturnError(errors.New("db down"))
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
			tc.expect(mock)
			if _, ok := h.emailGateAccess(gateRequest(tc.cookie), gateToken); ok != tc.want {
				t.Errorf("expected access=%v, got %v", tc.want, ok)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestEmailGatePage_HasCodeStep(t *testing.T) {
	var buf bytes.Buffer
	if err := emailGatePageTemplate.Execute(&buf, emailGatePageData{Title: "Demo", ShareToken: gateToken, Nonce: "n"}); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	// Every 2xx used to reload straight back into the gate; 202 must show the code step.
	for _, want := range []string{`id="code-form"`, `res.status === 202`, `'/confirm'`, `/api/watch/` + gateToken + `/identify`} {
		if !strings.Contains(page, want) {
			t.Errorf("gate page is missing %q", want)
		}
	}
}

const playlistGateToken = "plidtoken123"

var gatePlaylistColumns = []string{"id", "require_email", "share_password", "verify_viewer_emails"}

func expectGatePlaylist(mock pgxmock.PgxPoolIface, requireEmail, verify bool) {
	mock.ExpectQuery(`SELECT p.id, p.require_email, p.share_password,\s+COALESCE\(o.verify_viewer_emails, u.verify_viewer_emails\)`).
		WithArgs(playlistGateToken).
		WillReturnRows(pgxmock.NewRows(gatePlaylistColumns).AddRow("playlist-3", requireEmail, (*string)(nil), verify))
}

func TestIdentifyPlaylistViewer_VerificationOn_SendsCode(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGatePlaylist(mock, true, true)
	expectCodeIssuedFor(mock, playlistGateToken, "viewer@example.com")

	rec := postJSON(h.IdentifyPlaylistViewer, "/api/watch/playlist/{shareToken}/identify", "/api/watch/playlist/"+playlistGateToken+"/identify", map[string]string{"email": "viewer@example.com"})

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("expected no cookie before the code is confirmed")
	}
	if _, n := sender.last(); n != 1 {
		t.Errorf("expected one code sent, got %d", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestIdentifyPlaylistViewer_VerificationOn_UngatedSendsNothing(t *testing.T) {
	sender := &fakeCodeSender{hasBackend: true}
	h, mock := newCodeHandler(t, sender)
	expectGatePlaylist(mock, false, true)

	rec := postJSON(h.IdentifyPlaylistViewer, "/api/watch/playlist/{shareToken}/identify", "/api/watch/playlist/"+playlistGateToken+"/identify", map[string]string{"email": "viewer@example.com"})

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, n := sender.last(); n != 0 {
		t.Error("expected no code for a playlist without an email gate")
	}
}

func TestConfirmPlaylistViewer_SetsVerifiedCookieWithoutViewerRow(t *testing.T) {
	h, mock := newCodeHandler(t, &fakeCodeSender{hasBackend: true})
	hash := viewerCodeHash(testHMACSecret, playlistGateToken, "viewer@example.com", "042917")
	expectGatePlaylist(mock, true, true)
	mock.ExpectQuery(`UPDATE viewer_email_codes SET attempts = attempts \+ 1`).
		WithArgs(playlistGateToken, "viewer@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"code_hash", "attempts"}).AddRow(hash, 1))
	mock.ExpectExec(`UPDATE viewer_email_codes SET expires_at = '-infinity'`).
		WithArgs(playlistGateToken, "viewer@example.com", hash).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	rec := postJSON(h.ConfirmPlaylistViewer, "/api/watch/playlist/{shareToken}/identify/confirm", "/api/watch/playlist/"+playlistGateToken+"/identify/confirm", map[string]string{"email": "viewer@example.com", "code": "042917"})

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == emailGateCookieName(playlistGateToken) {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("expected a gate cookie")
	}
	if _, ok := verifyVerifiedEmailGateCookie(testHMACSecret, playlistGateToken, cookie.Value, time.Now()); !ok {
		t.Error("expected a verified cookie")
	}
	// Playlists never stored viewer rows; the mock fails on any unexpected insert.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestLoadPlaylistVideos_LocksVideosThatNeedACode(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	storage := &mockStorage{downloadURL: "https://s3.example.com/media"}
	h := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	thumb := "thumb.jpg"
	mock.ExpectQuery(`SELECT v.id, v.title, v.duration, v.share_token, v.content_type, v.file_key`).
		WithArgs("playlist-1").
		WillReturnRows(pgxmock.NewRows(playlistVideosColumns).
			AddRow("vid-1", "Open", 120, "vtokopen1234", "video/mp4", "k1", &thumb, false).
			AddRow("vid-2", "Gated", 120, "vtokgated123", "video/mp4", "k2", &thumb, true).
			AddRow("vid-3", "Verified", 120, "vtokverif123", "video/mp4", "k3", &thumb, true))

	req := httptest.NewRequest(http.MethodGet, "/watch/playlist/x", nil)
	req.AddCookie(&http.Cookie{
		Name:  emailGateCookieName("vtokverif123"),
		Value: signVerifiedEmailGateCookie(testHMACSecret, "vtokverif123", "viewer@example.com", time.Now().Add(time.Hour)),
	})

	items, err := h.loadPlaylistVideos(req, "playlist-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("expected all 3 videos listed, got %d", len(items))
	}
	if items[0].VideoURL == "" || items[2].VideoURL == "" {
		t.Error("expected media for the open video and the one the viewer verified for")
	}
	if items[1].VideoURL != "" || items[1].ThumbnailURL != "" || !items[1].Locked {
		t.Errorf("a gated video that needs a code leaked through the playlist: %+v", items[1])
	}
}

func TestPlaylistPages_LockedFirstVideoLinksToItsGate(t *testing.T) {
	render := map[string]func(videos []playlistWatchVideoItem) (string, error){
		"watch": func(videos []playlistWatchVideoItem) (string, error) {
			var b strings.Builder
			err := playlistWatchTemplate.Execute(&b, playlistWatchData{Title: "p", Videos: videos, VideosJSON: "[]"})
			return b.String(), err
		},
		"embed": func(videos []playlistWatchVideoItem) (string, error) {
			var b strings.Builder
			err := playlistEmbedTemplate.Execute(&b, playlistEmbedData{Title: "p", Videos: videos, VideosJSON: "[]"})
			return b.String(), err
		},
	}
	for name, fn := range render {
		t.Run(name, func(t *testing.T) {
			locked, err := fn([]playlistWatchVideoItem{{ID: "v1", Title: "Gated", ShareToken: "vtokgated123", Locked: true}})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(locked, `<video id="player" playsinline></video>`) {
				t.Error("a locked first video should render the player without a source")
			}
			if !strings.Contains(locked, "Verify your email to watch") || !strings.Contains(locked, "showLocked(videos[0])") {
				t.Error("a locked first video should show a link to its email gate")
			}
			open, err := fn([]playlistWatchVideoItem{{ID: "v1", Title: "Open", ShareToken: "vtokopen1234", VideoURL: "https://s3.example.com/v.mp4"}})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(open, `<video id="player" playsinline src="https://s3.example.com/v.mp4"></video>`) {
				t.Error("an open first video should still load its media")
			}
		})
	}
}
