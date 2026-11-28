package video

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"
)

const testHMACSecret = "test-hmac-secret-for-watch-auth"

func TestHashSharePassword_ReturnsBcryptHash(t *testing.T) {
	hash, err := hashSharePassword("mysecret")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hash == "" {
		t.Error("expected non-empty hash")
	}
	if hash == "mysecret" {
		t.Error("hash should not equal plaintext password")
	}
}

func TestCheckSharePassword_CorrectPassword(t *testing.T) {
	hash, err := hashSharePassword("mysecret")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !checkSharePassword(hash, "mysecret") {
		t.Error("expected correct password to match")
	}
}

func TestCheckSharePassword_WrongPassword(t *testing.T) {
	hash, err := hashSharePassword("mysecret")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if checkSharePassword(hash, "wrongpassword") {
		t.Error("expected wrong password to not match")
	}
}

func TestWatchCookieName_UsesTokenPrefix(t *testing.T) {
	name := watchCookieName("abcdefghijkl")
	if name != "wa_abcdefgh" {
		t.Errorf("expected wa_abcdefgh, got %s", name)
	}
}

func TestWatchCookieName_ShortToken(t *testing.T) {
	name := watchCookieName("abc")
	if name != "wa_abc" {
		t.Errorf("expected wa_abc, got %s", name)
	}
}

func TestSignWatchCookie_ReturnsNonEmpty(t *testing.T) {
	sig := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab")
	if sig == "" {
		t.Error("expected non-empty signature")
	}
}

func TestSignWatchCookie_DeterministicForSameInput(t *testing.T) {
	sig1 := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab")
	sig2 := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab")
	if sig1 != sig2 {
		t.Error("expected same signature for same input")
	}
}

func TestSignWatchCookie_DifferentForDifferentPasswordHash(t *testing.T) {
	sig1 := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$aaaaaaaaaaaaaaaaaaaaa")
	sig2 := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$bbbbbbbbbbbbbbbbbbbbb")
	if sig1 == sig2 {
		t.Error("expected different signatures for different password hashes")
	}
}

func TestVerifyWatchCookie_ValidSignature(t *testing.T) {
	sig := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab")
	if !verifyWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab", sig) {
		t.Error("expected valid signature to verify")
	}
}

func TestVerifyWatchCookie_InvalidSignature(t *testing.T) {
	if verifyWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab", "invalidsig") {
		t.Error("expected invalid signature to fail verification")
	}
}

func TestVerifyWatchCookie_WrongSecret(t *testing.T) {
	sig := signWatchCookie(testHMACSecret, "sharetoken", "$2a$10$abcdefghij1234567890ab")
	if verifyWatchCookie("wrong-secret", "sharetoken", "$2a$10$abcdefghij1234567890ab", sig) {
		t.Error("expected verification to fail with wrong secret")
	}
}

func TestSetWatchCookie_SetsCookieOnResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	setWatchCookie(rec, "abcdefghijkl", "sigvalue", false)

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != "wa_abcdefgh" {
		t.Errorf("expected cookie name wa_abcdefgh, got %s", c.Name)
	}
	if c.Value != "sigvalue" {
		t.Errorf("expected cookie value sigvalue, got %s", c.Value)
	}
	if !c.HttpOnly {
		t.Error("expected HttpOnly cookie")
	}
	if c.SameSite != http.SameSiteNoneMode {
		t.Errorf("expected SameSiteNone, got %v", c.SameSite)
	}
	if c.Secure {
		t.Error("expected non-secure cookie when secure=false")
	}
}

func TestSetWatchCookie_SecureFlag(t *testing.T) {
	rec := httptest.NewRecorder()
	setWatchCookie(rec, "abcdefghijkl", "sigvalue", true)

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	if !cookies[0].Secure {
		t.Error("expected secure cookie when secure=true")
	}
}

func TestHasValidWatchCookie_ValidCookie(t *testing.T) {
	passwordHash := "$2a$10$abcdefghij1234567890ab"
	sig := signWatchCookie(testHMACSecret, "sharetoken12", passwordHash)

	req := httptest.NewRequest(http.MethodGet, "/watch/sharetoken12", nil)
	req.AddCookie(&http.Cookie{
		Name:  watchCookieName("sharetoken12"),
		Value: sig,
	})

	if !hasValidWatchCookie(req, testHMACSecret, "sharetoken12", passwordHash) {
		t.Error("expected valid cookie to pass verification")
	}
}

func TestHasValidWatchCookie_NoCookie(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/watch/sharetoken12", nil)
	if hasValidWatchCookie(req, testHMACSecret, "sharetoken12", "$2a$10$abcdefghij1234567890ab") {
		t.Error("expected no cookie to fail verification")
	}
}

func TestHasValidWatchCookie_InvalidCookie(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/watch/sharetoken12", nil)
	req.AddCookie(&http.Cookie{
		Name:  watchCookieName("sharetoken12"),
		Value: "garbage",
	})

	if hasValidWatchCookie(req, testHMACSecret, "sharetoken12", "$2a$10$abcdefghij1234567890ab") {
		t.Error("expected invalid cookie to fail verification")
	}
}

// --- VerifyWatchPassword Handler Tests ---

func TestVerifyWatchPassword_CorrectPassword(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"

	mock.ExpectQuery(`SELECT share_password FROM videos WHERE share_token = \$1 AND status IN \('ready', 'processing'\)`).
		WithArgs(shareToken).
		WillReturnRows(pgxmock.NewRows([]string{"share_password"}).AddRow(&passwordHash))

	body, _ := json.Marshal(map[string]string{"password": "secret123"})
	r := chi.NewRouter()
	r.Post("/api/watch/{shareToken}/verify", handler.VerifyWatchPassword)

	req := httptest.NewRequest(http.MethodPost, "/api/watch/"+shareToken+"/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	if cookies[0].Name != watchCookieName(shareToken) {
		t.Errorf("expected cookie name %s, got %s", watchCookieName(shareToken), cookies[0].Name)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestVerifyWatchPassword_WrongPassword(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"

	mock.ExpectQuery(`SELECT share_password FROM videos WHERE share_token = \$1 AND status IN \('ready', 'processing'\)`).
		WithArgs(shareToken).
		WillReturnRows(pgxmock.NewRows([]string{"share_password"}).AddRow(&passwordHash))

	body, _ := json.Marshal(map[string]string{"password": "wrongpassword"})
	r := chi.NewRouter()
	r.Post("/api/watch/{shareToken}/verify", handler.VerifyWatchPassword)

	req := httptest.NewRequest(http.MethodPost, "/api/watch/"+shareToken+"/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d: %s", http.StatusForbidden, rec.Code, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestVerifyWatchPassword_NoPasswordSet(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	storage := &mockStorage{}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"

	mock.ExpectQuery(`SELECT share_password FROM videos WHERE share_token = \$1 AND status IN \('ready', 'processing'\)`).
		WithArgs(shareToken).
		WillReturnRows(pgxmock.NewRows([]string{"share_password"}).AddRow((*string)(nil)))

	body, _ := json.Marshal(map[string]string{"password": "anything"})
	r := chi.NewRouter()
	r.Post("/api/watch/{shareToken}/verify", handler.VerifyWatchPassword)

	req := httptest.NewRequest(http.MethodPost, "/api/watch/"+shareToken+"/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestVerifyWatchPassword_VideoNotFound(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	storage := &mockStorage{}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"

	mock.ExpectQuery(`SELECT share_password FROM videos WHERE share_token = \$1 AND status IN \('ready', 'processing'\)`).
		WithArgs(shareToken).
		WillReturnError(errors.New("no rows"))

	body, _ := json.Marshal(map[string]string{"password": "secret123"})
	r := chi.NewRouter()
	r.Post("/api/watch/{shareToken}/verify", handler.VerifyWatchPassword)

	req := httptest.NewRequest(http.MethodPost, "/api/watch/"+shareToken+"/verify", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected status %d, got %d: %s", http.StatusNotFound, rec.Code, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

// --- Password-Protected Watch Handler Tests ---

func TestWatch_PasswordProtected_NoCookie(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{downloadURL: "https://s3.example.com/download"}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"
	createdAt := time.Date(2026, 2, 5, 14, 0, 0, 0, time.UTC)
	shareExpiresAt := time.Now().Add(7 * 24 * time.Hour)

	mock.ExpectQuery(`SELECT v.id, v.title, v.duration, v.file_key, u.name, v.created_at, v.share_expires_at`).
		WithArgs(shareToken).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "title", "duration", "file_key", "name", "created_at", "share_expires_at", "thumbnail_key", "share_password", "transcript_key", "transcript_json", "transcript_status", "user_id", "email", "view_notification", "content_type", "ub_company_name", "ub_logo_key", "ub_color_background", "ub_color_surface", "ub_color_text", "ub_color_accent", "ub_footer_text", "ub_custom_css", "ob_company_name", "ob_logo_key", "ob_color_background", "ob_color_surface", "ob_color_text", "ob_color_accent", "ob_footer_text", "ob_custom_css", "vb_company_name", "vb_logo_key", "vb_color_background", "vb_color_surface", "vb_color_text", "vb_color_accent", "vb_footer_text", "cta_text", "cta_url", "summary", "chapters", "summary_status", "document", "document_status", "organization_id", "email_gate_enabled"}).
				AddRow("video-001", "Demo Recording", 180, "recordings/user-1/abc.webm", "Alex Neamtu", createdAt, &shareExpiresAt, (*string)(nil), &passwordHash, (*string)(nil), (*string)(nil), "none", "owner-user-id", "owner@example.com", (*string)(nil), "video/webm", (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), "none", (*string)(nil), "none", (*string)(nil), false),
		)

	r := chi.NewRouter()
	r.Get("/watch/{shareToken}", handler.Watch)

	req := httptest.NewRequest(http.MethodGet, "/watch/"+shareToken, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d: %s", http.StatusForbidden, rec.Code, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestWatch_PasswordProtected_ValidCookie(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{downloadURL: "https://s3.example.com/download"}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"
	createdAt := time.Date(2026, 2, 5, 14, 0, 0, 0, time.UTC)
	shareExpiresAt := time.Now().Add(7 * 24 * time.Hour)
	videoID := "video-001"

	mock.ExpectQuery(`SELECT v.id, v.title, v.duration, v.file_key, u.name, v.created_at, v.share_expires_at`).
		WithArgs(shareToken).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "title", "duration", "file_key", "name", "created_at", "share_expires_at", "thumbnail_key", "share_password", "transcript_key", "transcript_json", "transcript_status", "user_id", "email", "view_notification", "content_type", "ub_company_name", "ub_logo_key", "ub_color_background", "ub_color_surface", "ub_color_text", "ub_color_accent", "ub_footer_text", "ub_custom_css", "ob_company_name", "ob_logo_key", "ob_color_background", "ob_color_surface", "ob_color_text", "ob_color_accent", "ob_footer_text", "ob_custom_css", "vb_company_name", "vb_logo_key", "vb_color_background", "vb_color_surface", "vb_color_text", "vb_color_accent", "vb_footer_text", "cta_text", "cta_url", "summary", "chapters", "summary_status", "document", "document_status", "organization_id", "email_gate_enabled"}).
				AddRow(videoID, "Demo Recording", 180, "recordings/user-1/abc.webm", "Alex Neamtu", createdAt, &shareExpiresAt, (*string)(nil), &passwordHash, (*string)(nil), (*string)(nil), "none", "owner-user-id", "owner@example.com", (*string)(nil), "video/webm", (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), "none", (*string)(nil), "none", (*string)(nil), false),
		)

	mock.ExpectExec(`INSERT INTO video_views`).
		WithArgs(videoID, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	sig := signWatchCookie(testHMACSecret, shareToken, passwordHash)

	r := chi.NewRouter()
	r.Get("/watch/{shareToken}", handler.Watch)

	req := httptest.NewRequest(http.MethodGet, "/watch/"+shareToken, nil)
	req.AddCookie(&http.Cookie{
		Name:  watchCookieName(shareToken),
		Value: sig,
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	time.Sleep(100 * time.Millisecond)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestWatchDownload_PasswordProtected_NoCookie(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{downloadDispositionURL: "https://s3.example.com/download"}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"
	shareExpiresAt := time.Now().Add(7 * 24 * time.Hour)

	mock.ExpectQuery(`SELECT title, file_key, share_expires_at, share_password, content_type, download_enabled, email_gate_enabled FROM videos WHERE share_token = \$1 AND status IN \('ready', 'processing'\)`).
		WithArgs(shareToken).
		WillReturnRows(pgxmock.NewRows([]string{"title", "file_key", "share_expires_at", "share_password", "content_type", "download_enabled", "email_gate_enabled"}).
			AddRow("Demo Recording", "recordings/user-1/abc.webm", &shareExpiresAt, &passwordHash, "video/webm", true, false))

	r := chi.NewRouter()
	r.Get("/api/watch/{shareToken}/download", handler.WatchDownload)

	req := httptest.NewRequest(http.MethodGet, "/api/watch/"+shareToken+"/download", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d: %s", http.StatusForbidden, rec.Code, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

func TestEmailGateCookie(t *testing.T) {
	hmacSecret := "test-secret"
	shareToken := "token1234567"

	t.Run("cookie name", func(t *testing.T) {
		name := emailGateCookieName(shareToken)
		if name != "eg_token123" {
			t.Fatalf("expected eg_token123, got %s", name)
		}
	})

	t.Run("sign and verify", func(t *testing.T) {
		email := "alice@example.com"
		value := signEmailGateCookie(hmacSecret, shareToken, email)
		got, ok := verifyEmailGateCookie(hmacSecret, shareToken, value)
		if !ok {
			t.Fatal("expected valid cookie")
		}
		if got != email {
			t.Fatalf("expected email %s, got %s", email, got)
		}
	})

	t.Run("pipe in local part round-trips through a browser", func(t *testing.T) {
		email := "a|b@example.com"
		rec := httptest.NewRecorder()
		setEmailGateCookie(rec, shareToken, signEmailGateCookie(hmacSecret, shareToken, email), true)
		req := httptest.NewRequest(http.MethodGet, "/watch/"+shareToken, nil)
		for _, c := range rec.Result().Cookies() {
			req.AddCookie(c)
		}
		got, ok := hasValidEmailGateCookie(req, hmacSecret, shareToken)
		if !ok || got != email {
			t.Fatalf("expected %q to verify, got %q ok=%v", email, got, ok)
		}
	})

	t.Run("invalid signature rejected", func(t *testing.T) {
		_, ok := verifyEmailGateCookie(hmacSecret, shareToken, "bad@email.com|invalidsig")
		if ok {
			t.Fatal("expected invalid cookie")
		}
	})
}

func TestIdentifyViewer(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	handler := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)

	mock.ExpectQuery(`SELECT v.id FROM videos`).
		WithArgs("validtoken1").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("vid-1"))

	mock.ExpectExec(`INSERT INTO video_viewers`).
		WithArgs("vid-1", "alice@example.com", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	body := strings.NewReader(`{"email":"alice@example.com"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/watch/validtoken1/identify", body)
	r := chi.NewRouter()
	r.Post("/api/watch/{shareToken}/identify", handler.IdentifyViewer)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	cookies := rec.Result().Cookies()
	found := false
	for _, c := range cookies {
		if c.Name == "eg_validtok" {
			found = true
		}
	}
	if !found {
		t.Error("expected email gate cookie to be set")
	}

	time.Sleep(100 * time.Millisecond)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestWatchPage_PasswordProtected_ShowsPasswordForm(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	passwordHash, _ := hashSharePassword("secret123")
	storage := &mockStorage{downloadURL: "https://s3.example.com/download"}
	handler := NewHandler(mock, storage, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	shareToken := "abc123defghi"
	createdAt := time.Date(2026, 2, 5, 14, 0, 0, 0, time.UTC)
	shareExpiresAt := time.Now().Add(7 * 24 * time.Hour)

	mock.ExpectQuery(`SELECT v.id, v.title, v.file_key, u.name, v.created_at, v.share_expires_at, v.thumbnail_key`).
		WithArgs(shareToken).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "title", "file_key", "name", "created_at", "share_expires_at", "thumbnail_key", "share_password", "comment_mode", "transcript_key", "transcript_json", "transcript_status", "user_id", "email", "view_notification", "content_type", "ub_company_name", "ub_logo_key", "ub_color_background", "ub_color_surface", "ub_color_text", "ub_color_accent", "ub_footer_text", "ub_custom_css", "ob_company_name", "ob_logo_key", "ob_color_background", "ob_color_surface", "ob_color_text", "ob_color_accent", "ob_footer_text", "ob_custom_css", "vb_company_name", "vb_logo_key", "vb_color_background", "vb_color_surface", "vb_color_text", "vb_color_accent", "vb_footer_text", "download_enabled", "cta_text", "cta_url", "email_gate_enabled", "summary", "chapters", "summary_status", "duration", "subscription_plan", "status", "organization_id"}).
				AddRow("vid-1", "Demo Recording", "recordings/user-1/abc.webm", "Alex Neamtu", createdAt, &shareExpiresAt, (*string)(nil), &passwordHash, "disabled", (*string)(nil), (*string)(nil), "none", "owner-user-id", "owner@example.com", (*string)(nil), "video/webm", (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), (*string)(nil), true, (*string)(nil), (*string)(nil), false, (*string)(nil), (*string)(nil), "none", 0, "free", "ready", (*string)(nil)),
		)

	r := chi.NewRouter()
	r.Get("/watch/{shareToken}", handler.WatchPage)

	req := httptest.NewRequest(http.MethodGet, "/watch/"+shareToken, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	if !strings.Contains(body, "password protected") {
		t.Error("expected password page to contain 'password protected'")
	}
	if !strings.Contains(body, "password-form") {
		t.Error("expected password page to contain password form")
	}
	if strings.Contains(body, "<video") {
		t.Error("expected password page to NOT contain video player")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

// SR-12: watch and email-gate cookies were HMAC'd with the raw JWT signing key.
// Key separation is cheap; sharing one key across purposes is the kind of thing
// that only becomes a problem once some other message format collides with it.
func TestWatchCookieKeyIsSeparatedFromJWTSecret(t *testing.T) {
	const secret = "shared-jwt-secret"
	const shareToken = "abc123defghi"
	const passwordHash = "$2a$10$abcdefghijklmnopqrstuv"

	rawKeyMAC := hmac.New(sha256.New, []byte(secret))
	rawKeyMAC.Write([]byte(shareToken + "|" + passwordHash[:16]))
	rawKeySignature := hex.EncodeToString(rawKeyMAC.Sum(nil))

	if got := signWatchCookie(secret, shareToken, passwordHash); got == rawKeySignature {
		t.Error("watch cookie is still signed with the raw JWT secret")
	}

	// Separation must not break the cookie's own round trip.
	if !verifyWatchCookie(secret, shareToken, passwordHash, signWatchCookie(secret, shareToken, passwordHash)) {
		t.Error("watch cookie failed to verify against its own signature")
	}
}

func TestEmailGateCookieUsesADistinctKeyFromWatchCookies(t *testing.T) {
	const secret = "shared-jwt-secret"
	const shareToken = "abc123defghi"

	gate := signEmailGateCookie(secret, shareToken, "viewer@example.com")
	watch := signWatchCookie(secret, shareToken, "viewer@example.com")

	if strings.HasSuffix(gate, watch) {
		t.Error("email-gate and watch cookies share a signing key")
	}

	if _, ok := verifyEmailGateCookie(secret, shareToken, gate); !ok {
		t.Error("email-gate cookie failed to verify against its own signature")
	}
}

type stubMailResolver struct {
	mx      []*net.MX
	mxErr   error
	hostErr error
	lookups *int
}

func (s stubMailResolver) LookupMX(context.Context, string) ([]*net.MX, error) {
	if s.lookups != nil {
		*s.lookups++
	}
	return s.mx, s.mxErr
}

func (s stubMailResolver) LookupHost(context.Context, string) ([]string, error) {
	if s.lookups != nil {
		*s.lookups++
	}
	return nil, s.hostErr
}

var unknownDomainResolver = stubMailResolver{
	mxErr:   &net.DNSError{Err: "no such host", IsNotFound: true},
	hostErr: &net.DNSError{Err: "no such host", IsNotFound: true},
}

func postIdentify(handler http.HandlerFunc, pattern, path, email string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"email": email})
	r := chi.NewRouter()
	r.Post(pattern, handler)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
	return rec
}

func assertGateRejected(t *testing.T, rec *httptest.ResponseRecorder, wantMsg string) {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct{ Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != wantMsg {
		t.Errorf("expected error %q, got %s", wantMsg, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("expected no email gate cookie")
	}
}

func TestIdentifyViewer_RejectsMalformedEmail(t *testing.T) {
	for _, email := range []string{"a@b", "alice@", "Alice <alice@example.com>", "not an email@example.com", "ü@example.com"} {
		t.Run(email, func(t *testing.T) {
			mock, err := pgxmock.NewPool()
			if err != nil {
				t.Fatal(err)
			}
			defer mock.Close()
			handler := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)

			rec := postIdentify(handler.IdentifyViewer, "/api/watch/{shareToken}/identify", "/api/watch/validtoken1/identify", email)

			assertGateRejected(t, rec, "enter a valid email address")
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("unmet expectations: %v", err)
			}
		})
	}
}

func TestIdentifyViewer_RejectsUndeliverableDomain(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	handler := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	handler.SetMailResolver(unknownDomainResolver)

	mock.ExpectQuery(`SELECT v.id FROM videos`).
		WithArgs("validtoken1").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("vid-1"))

	rec := postIdentify(handler.IdentifyViewer, "/api/watch/{shareToken}/identify", "/api/watch/validtoken1/identify", "alice@gmail.con")

	assertGateRejected(t, rec, "this email domain can't receive mail, check for typos")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestIdentifyViewer_UnknownTokenSkipsDNS(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	handler := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	lookups := 0
	resolver := unknownDomainResolver
	resolver.lookups = &lookups
	handler.SetMailResolver(resolver)

	mock.ExpectQuery(`SELECT v.id FROM videos`).
		WithArgs("missingtoken").
		WillReturnError(pgx.ErrNoRows)

	rec := postIdentify(handler.IdentifyViewer, "/api/watch/{shareToken}/identify", "/api/watch/missingtoken/identify", "alice@gmail.con")

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if lookups != 0 {
		t.Errorf("expected no DNS lookups for an unknown share token, got %d", lookups)
	}
}
