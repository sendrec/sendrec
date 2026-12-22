package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	pgx "github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"
	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/billing"
	"github.com/sendrec/sendrec/internal/email"
	"github.com/sendrec/sendrec/internal/server"
)

// --- Mock types ---

type mockPinger struct{ err error }

func (m *mockPinger) Ping(ctx context.Context) error { return m.err }

type mockStorage struct{}

func (m *mockStorage) GenerateUploadURL(ctx context.Context, key string, contentType string, contentLength int64, expiry time.Duration) (string, error) {
	return "https://example.com/upload", nil
}

func (m *mockStorage) GenerateDownloadURL(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return "https://example.com/download", nil
}

func (m *mockStorage) GenerateDownloadURLWithDisposition(ctx context.Context, key string, filename string, expiry time.Duration) (string, error) {
	return "https://example.com/download?disposition=attachment", nil
}

func (m *mockStorage) DeleteObject(ctx context.Context, key string) error {
	return nil
}

func (m *mockStorage) HeadObject(ctx context.Context, key string) (int64, string, error) {
	return 1024, "video/webm", nil
}

func (m *mockStorage) DownloadToFile(_ context.Context, _ string, _ string) error {
	return nil
}

func (m *mockStorage) UploadFile(_ context.Context, _ string, _ string, _ string) error {
	return nil
}

// --- Helpers ---

func newServerWithoutDB() *server.Server {
	return server.New(server.Config{})
}

func newServerWithSPA(webFS fstest.MapFS) *server.Server {
	return server.New(server.Config{WebFS: webFS})
}

func newServerWithDB(t *testing.T) (*server.Server, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}
	t.Cleanup(func() { mock.Close() })

	srv := server.New(server.Config{
		DB:                  mock,
		Pinger:              &mockPinger{err: nil},
		Storage:             &mockStorage{},
		JWTSecret:           "test-secret",
		BaseURL:             "https://localhost:8080",
		S3PublicEndpoint:    "https://storage.example.com",
		RegistrationEnabled: true,
	})
	return srv, mock
}

func testWebFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":     {Data: []byte("<html>app</html>")},
		"assets/app.js":  {Data: []byte("console.log('app')")},
		"assets/app.css": {Data: []byte("body{}")},
	}
}

func executeRequest(srv *server.Server, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func executeRequestWithBody(srv *server.Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// --- Health Endpoint (no DB) ---

func TestHealthEndpointReturnsOK(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointReportsVersion(t *testing.T) {
	srv := server.New(server.Config{Version: "v1.90.6"})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":"v1.90.6"}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointVersionIsAlwaysValidJSON(t *testing.T) {
	// `git describe` returns the tag bytes verbatim, and Git accepts a tag that
	// is not valid UTF-8. Go-syntax escaping would emit `\xff` here, which no
	// JSON parser accepts — and every SPA page parses this payload.
	srv := server.New(server.Config{Version: "v1.0-\xff"})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("health body is not valid JSON: %s", rec.Body.String())
	}

	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode health body: %v", err)
	}
	if body.Status != "ok" {
		t.Errorf("expected status %q, got %q", "ok", body.Status)
	}
}

func TestHealthEndpointContentType(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	contentType := rec.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("expected Content-Type %q, got %q", "application/json", contentType)
	}
}

// --- Health Endpoint (with DB) ---

func TestHealthEndpointWithPingSuccess(t *testing.T) {
	srv := server.New(server.Config{
		Pinger: &mockPinger{err: nil},
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointWithPingFailure(t *testing.T) {
	srv := server.New(server.Config{
		Pinger: &mockPinger{err: errors.New("connection refused")},
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503, got %d", rec.Code)
	}

	expected := `{"status":"unhealthy","error":"database unreachable"}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointIncludesRegistrationEnabled(t *testing.T) {
	srv := server.New(server.Config{
		Pinger:              &mockPinger{err: nil},
		RegistrationEnabled: true,
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	expected := `{"status":"ok","registrationEnabled":true,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointRegistrationDisabled(t *testing.T) {
	srv := server.New(server.Config{
		Pinger:              &mockPinger{err: nil},
		RegistrationEnabled: false,
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointPlanBadgeEnabled(t *testing.T) {
	srv := server.New(server.Config{
		Pinger:           &mockPinger{err: nil},
		PlanBadgeEnabled: true,
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":true,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

func TestHealthEndpointPlanBadgeDefaultDisabled(t *testing.T) {
	srv := server.New(server.Config{
		Pinger: &mockPinger{err: nil},
	})
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

// --- Server with nil DB ---

func TestNilDBStillRegistersHealthEndpoint(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if rec.Code != http.StatusOK {
		t.Errorf("health endpoint should be accessible without DB, got status %d", rec.Code)
	}
}

func TestNilDBAuthRoutesNotRegistered(t *testing.T) {
	srv := newServerWithoutDB()

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/auth/register"},
		{http.MethodPost, "/api/auth/login"},
		{http.MethodPost, "/api/auth/refresh"},
		{http.MethodPost, "/api/auth/logout"},
	}

	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			rec := executeRequest(srv, route.method, route.path)
			if rec.Code != http.StatusNotFound {
				t.Errorf("expected 404 for %s %s without DB, got %d", route.method, route.path, rec.Code)
			}
		})
	}
}

func TestNilDBVideoRoutesNotRegistered(t *testing.T) {
	srv := newServerWithoutDB()

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/videos/"},
		{http.MethodGet, "/api/videos/"},
		{http.MethodPatch, "/api/videos/some-id"},
		{http.MethodDelete, "/api/videos/some-id"},
		{http.MethodGet, "/api/watch/some-token"},
		{http.MethodPost, "/api/watch/some-token/verify"},
		{http.MethodGet, "/watch/some-token"},
	}

	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			rec := executeRequest(srv, route.method, route.path)
			if rec.Code != http.StatusNotFound {
				t.Errorf("expected 404 for %s %s without DB, got %d", route.method, route.path, rec.Code)
			}
		})
	}
}

// --- Server with DB: auth routes registered ---

func TestAuthRoutesRegisteredWithDB(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/register", "{}")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected auth/register to be registered (not 404), got %d", rec.Code)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty register body, got %d", rec.Code)
	}
}

func TestLoginRouteRegisteredWithDB(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/login", "{}")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected auth/login to be registered (not 404), got %d", rec.Code)
	}
}

func TestRefreshRouteRegisteredWithDB(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequest(srv, http.MethodPost, "/api/auth/refresh")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected auth/refresh to be registered (not 404), got %d", rec.Code)
	}
}

func TestLogoutRouteRegisteredWithDB(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequest(srv, http.MethodPost, "/api/auth/logout")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected auth/logout to be registered (not 404), got %d", rec.Code)
	}
}

// --- Server with DB: video routes registered ---

func TestVideoCreateRouteRequiresAuth(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequestWithBody(srv, http.MethodPost, "/api/videos/", "{}")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected /api/videos/ to be registered (not 404), got %d", rec.Code)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated video create, got %d", rec.Code)
	}
}

func TestVideoRoutesRateLimited(t *testing.T) {
	srv, _ := newServerWithDB(t)

	var lastCode int
	for i := 0; i < 30; i++ {
		rec := executeRequestWithBody(srv, http.MethodPost, "/api/videos/", "{}")
		lastCode = rec.Code
		if lastCode == http.StatusTooManyRequests {
			return
		}
	}

	t.Errorf("expected 429 after bursts, last status %d", lastCode)
}

func TestVideoListRouteRequiresAuth(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequest(srv, http.MethodGet, "/api/videos/")
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected GET /api/videos/ to be registered (not 404), got %d", rec.Code)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated video list, got %d", rec.Code)
	}
}

func TestTranscriptRoutesDoNotShadow(t *testing.T) {
	srv, mock := newServerWithDB(t)

	token, err := auth.GenerateAccessToken("test-secret", "user-1")
	if err != nil {
		t.Fatalf("failed to generate access token: %v", err)
	}

	// GET must reach GetTranscript, not be shadowed by a separate Route
	// subtree registered for POST under the same path.
	mock.ExpectQuery(`SELECT transcript_status, transcript_json FROM videos WHERE id = \$1 AND user_id = \$2 AND organization_id IS NULL AND status != 'deleted'`).
		WithArgs("11111111-1111-4111-8111-111111111111", "user-1").
		WillReturnError(pgx.ErrNoRows)

	getReq := httptest.NewRequest(http.MethodGet, "/api/videos/11111111-1111-4111-8111-111111111111/transcript", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)

	if getRec.Code == http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/videos/{id}/transcript returned 405: shadowed by the POST-only route subtree")
	}
	if getRec.Code == http.StatusNotFound && strings.Contains(getRec.Body.String(), "404 page not found") {
		t.Fatalf("GET /api/videos/{id}/transcript did not route to a handler at all: %d %s", getRec.Code, getRec.Body.String())
	}

	// POST must still reach UploadTranscript.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "transcript.vtt")
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	if _, err := part.Write([]byte("not a vtt")); err != nil {
		t.Fatalf("failed to write form file content: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("failed to close multipart writer: %v", err)
	}

	mock.ExpectQuery(`SELECT user_id, share_token, media_version FROM videos WHERE id = \$1 AND user_id = \$2 AND organization_id IS NULL AND status = 'ready'`).
		WithArgs("11111111-1111-4111-8111-111111111111", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"user_id", "share_token", "media_version"}).AddRow("user-1", "tok", 0))

	postReq := httptest.NewRequest(http.MethodPost, "/api/videos/11111111-1111-4111-8111-111111111111/transcript", &buf)
	postReq.Header.Set("Content-Type", mw.FormDataContentType())
	postReq.Header.Set("Authorization", "Bearer "+token)
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)

	if postRec.Code != http.StatusBadRequest || !strings.Contains(postRec.Body.String(), "invalid WebVTT file") {
		t.Fatalf("expected POST to reach UploadTranscript (400 invalid WebVTT file), got %d %s", postRec.Code, postRec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet pgxmock expectations: %v", err)
	}
}

// The ids are uuid columns, so anything else names no video or comment. Letting
// it reach the database turned it into a 500; the mock expects no query.
func TestVideoRoutesRejectMalformedIDs(t *testing.T) {
	srv, mock := newServerWithDB(t)
	token, err := auth.GenerateAccessToken("test-secret", "user-1")
	if err != nil {
		t.Fatal(err)
	}
	const videoID = "11111111-1111-4111-8111-111111111111"

	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/videos/not-a-uuid", ""},
		{http.MethodPut, "/api/videos/not-a-uuid/transcript-hidden", `{"transcriptHidden":true}`},
		{http.MethodPut, "/api/videos/not-a-uuid/download-enabled", `{"downloadEnabled":true}`},
		{http.MethodGet, "/api/videos/not-a-uuid/transcript", ""},
		{http.MethodDelete, "/api/videos/" + videoID + "/comments/not-a-uuid", ""},
	} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("%s %s: expected a JSON 404, got %d %s", route.method, route.path, rec.Code, rec.Body.String())
		}
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestUploadTranscriptRouteAcceptsBodyOverGenericLimit(t *testing.T) {
	srv, mock := newServerWithDB(t)

	// The /api/videos group caps bodies at 64KB for every other route, but
	// transcript uploads are allowed up to 5MB. A body comfortably over 64KB
	// (well under 5MB) must reach the handler, not fail at the transport
	// layer with "request body too large".
	body := strings.Repeat("a", 200*1024)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "transcript.vtt")
	if err != nil {
		t.Fatalf("failed to create form file: %v", err)
	}
	if _, err := part.Write([]byte(body)); err != nil {
		t.Fatalf("failed to write form file content: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("failed to close multipart writer: %v", err)
	}

	token, err := auth.GenerateAccessToken("test-secret", "user-1")
	if err != nil {
		t.Fatalf("failed to generate access token: %v", err)
	}

	mock.ExpectQuery(`SELECT user_id, share_token, media_version FROM videos WHERE id = \$1 AND user_id = \$2 AND organization_id IS NULL AND status = 'ready'`).
		WithArgs("11111111-1111-4111-8111-111111111111", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"user_id", "share_token", "media_version"}).AddRow("user-1", "tok", 0))

	req := httptest.NewRequest(http.MethodPost, "/api/videos/11111111-1111-4111-8111-111111111111/transcript", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("body was rejected by the generic 64KB limit instead of reaching the handler: %d %s", rec.Code, rec.Body.String())
	}
	// Body isn't valid WebVTT, so the handler should get past the size
	// check and reject it with 400 "invalid WebVTT file", not fail earlier
	// at the transport layer with a body-too-large error.
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid WebVTT file") {
		t.Fatalf("expected 400 invalid WebVTT file (proving the body was fully read), got %d %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expected handler to reach ownership query, proving body was not truncated: %v", err)
	}
}

func TestWatchRouteRegisteredWithDB(t *testing.T) {
	srv, mock := newServerWithDB(t)

	mock.ExpectQuery("SELECT v.id, v.title, v.duration, v.file_key").
		WithArgs("some-token").
		WillReturnError(errors.New("no rows"))

	rec := executeRequest(srv, http.MethodGet, "/api/watch/some-token")

	// The route is registered if the handler hit the DB mock and returned
	// its own "video not found" error (not the router's default 404).
	body := rec.Body.String()
	if !strings.Contains(body, "video not found") {
		t.Errorf("expected handler response with 'video not found', got %d %q", rec.Code, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("route /api/watch/{shareToken} not registered: mock expectation unmet: %v", err)
	}
}

func TestWatchPageRouteRegisteredWithDB(t *testing.T) {
	srv, mock := newServerWithDB(t)

	mock.ExpectQuery("SELECT v.id, v.title, v.file_key").
		WithArgs("some-token").
		WillReturnError(errors.New("no rows"))

	executeRequest(srv, http.MethodGet, "/watch/some-token")

	// The route is registered if the handler hit the DB mock expectation.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("route /watch/{shareToken} not registered: mock expectation unmet: %v", err)
	}
}

func TestPasswordRouteRequiresAuth(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequestWithBody(srv, http.MethodPut, "/api/videos/some-id/password", `{"password":"secret"}`)
	if rec.Code == http.StatusNotFound {
		t.Errorf("expected PUT /api/videos/{id}/password to be registered (not 404), got %d", rec.Code)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for unauthenticated password set, got %d", rec.Code)
	}
}

func TestSCIMPutUserRouteRequiresAuth(t *testing.T) {
	srv, mock := newServerWithDB(t)

	token := "scim_test_token_123"
	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	mock.ExpectQuery(`SELECT st\.token_hash, o\.subscription_plan FROM organization_scim_tokens st JOIN organizations o ON o\.id = st\.organization_id WHERE st\.organization_id = \$1`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"token_hash", "subscription_plan"}).AddRow(tokenHash, "business"))

	mock.ExpectQuery(`SELECT u\.id, u\.email, u\.name`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"id", "email", "name", "external_id", "active"}).
			AddRow("user-1", "jane@example.com", "Jane", "ext-123", true))
	mock.ExpectQuery(`SELECT u\.password = ''`).
		WithArgs("user-1", "org-1").
		WillReturnRows(pgxmock.NewRows([]string{"managed"}).AddRow(true))

	mock.ExpectExec(`UPDATE users SET email = \$1, name = \$2 WHERE id = \$3`).
		WithArgs("jane.updated@example.com", "Jane Updated", "user-1").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	mock.ExpectExec(`INSERT INTO organization_members`).
		WithArgs("org-1", "user-1", "member").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-1", "scim:org-1", "ext-123", "jane.updated@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	mock.ExpectQuery(`SELECT`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"id", "email", "name", "external_id", "active"}).
			AddRow("user-1", "jane.updated@example.com", "Jane Updated", "ext-123", true))

	req := httptest.NewRequest(http.MethodPut, "/api/organizations/org-1/scim/v2/Users/user-1", strings.NewReader(`{
		"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"],
		"userName": "jane.updated@example.com",
		"name": {"formatted": "Jane Updated"},
		"externalId": "ext-123",
		"active": true
	}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/scim+json")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 for registered SCIM PUT route, got %d; body: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("expected SCIM PUT handler queries to run: %v", err)
	}
}

func TestVerifyWatchPasswordRouteRegistered(t *testing.T) {
	srv, mock := newServerWithDB(t)

	mock.ExpectQuery("SELECT share_password FROM videos").
		WithArgs("some-token").
		WillReturnError(errors.New("no rows"))

	rec := executeRequestWithBody(srv, http.MethodPost, "/api/watch/some-token/verify", `{"password":"test"}`)

	body := rec.Body.String()
	if !strings.Contains(body, "video not found") {
		t.Errorf("expected handler response with 'video not found', got %d %q", rec.Code, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("route /api/watch/{shareToken}/verify not registered: mock expectation unmet: %v", err)
	}
}

// --- Auth routes have rate limiting ---

func TestAuthRoutesRateLimited(t *testing.T) {
	srv, _ := newServerWithDB(t)

	var lastCode int
	for i := 0; i < 20; i++ {
		rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/register", "{}")
		lastCode = rec.Code
		if lastCode == http.StatusTooManyRequests {
			return
		}
	}
	t.Errorf("expected 429 after many rapid requests, last status was %d", lastCode)
}

// Every page load refreshes the session. Sharing the login limit meant a few
// quick reloads, or a few colleagues behind one address, signed people out.
// Refresh gets its own, looser bucket, and spending the login bucket leaves
// it alone. #272.
func TestRefreshHasItsOwnRateLimit(t *testing.T) {
	srv, _ := newServerWithDB(t)

	for i := 0; i < 10; i++ {
		executeRequestWithBody(srv, http.MethodPost, "/api/auth/login", "{}")
	}
	if rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/login", "{}"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("login should be throttled by now, got %d", rec.Code)
	}

	for i := 0; i < 15; i++ {
		if rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/refresh", ""); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("refresh %d throttled by the login limit", i+1)
		}
	}

	// Still limited, just not by the login budget.
	for i := 0; i < 100; i++ {
		if rec := executeRequestWithBody(srv, http.MethodPost, "/api/auth/refresh", ""); rec.Code == http.StatusTooManyRequests {
			return
		}
	}
	t.Error("refresh should still be rate limited")
}

// --- SPA File Server ---

func TestSPAServesExistingFiles(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/assets/app.js")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200 for existing file, got %d", rec.Code)
	}

	expected := "console.log('app')"
	if rec.Body.String() != expected {
		t.Errorf("expected body %q, got %q", expected, rec.Body.String())
	}
}

// Vite puts a content hash in every name under /assets/, so those never go
// stale. Everything else, and a miss under /assets/, has to be asked for again.
func TestSPACachesOnlyBuiltAssets(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	for path, want := range map[string]string{
		"/assets/app.js":     "public, max-age=31536000, immutable",
		"/assets/missing.js": "",
		"/":                  "",
		"/library":           "",
	} {
		if got := executeRequest(srv, http.MethodGet, path).Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, want)
		}
	}
}

func TestSPAFallbackToIndexForUnknownPaths(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/dashboard/settings")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200 for SPA fallback, got %d", rec.Code)
	}

	expected := "<html>app</html>"
	body := rec.Body.String()
	if body != expected {
		t.Errorf("expected index.html content %q, got %q", expected, body)
	}
}

func TestSPAServesIndexForRootPath(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200 for root path, got %d", rec.Code)
	}

	expected := "<html>app</html>"
	body := rec.Body.String()
	if body != expected {
		t.Errorf("expected index.html content %q, got %q", expected, body)
	}
}

func TestSPAServesCorrectContentTypeForJS(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/assets/app.js")

	contentType := rec.Header().Get("Content-Type")
	expected := "text/javascript; charset=utf-8"
	if contentType != expected {
		t.Errorf("expected Content-Type %q for JS file, got %q", expected, contentType)
	}
}

func TestSPAServesCorrectContentTypeForCSS(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/assets/app.css")

	contentType := rec.Header().Get("Content-Type")
	expected := "text/css; charset=utf-8"
	if contentType != expected {
		t.Errorf("expected Content-Type %q for CSS file, got %q", expected, contentType)
	}
}

func TestSPAFallbackForDeeplyNestedPaths(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/some/deeply/nested/route")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200 for SPA fallback on nested path, got %d", rec.Code)
	}

	expected := "<html>app</html>"
	body := rec.Body.String()
	if body != expected {
		t.Errorf("expected index.html content for nested path, got %q", body)
	}
}

func TestSPAReturns404ForMissingStaticFiles(t *testing.T) {
	srv := newServerWithSPA(testWebFS())

	paths := []string{"/images/logo1.png", "/assets/missing.js", "/favicon.ico"}
	for _, path := range paths {
		rec := executeRequest(srv, http.MethodGet, path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: expected status 404 for missing static file, got %d", path, rec.Code)
		}
		contentType := rec.Header().Get("Content-Type")
		if contentType != "text/html; charset=utf-8" {
			t.Errorf("%s: expected Content-Type text/html, got %q", path, contentType)
		}
		expected := "<html>app</html>"
		if rec.Body.String() != expected {
			t.Errorf("%s: expected index.html content, got %q", path, rec.Body.String())
		}
	}
}

func TestSPAInjectsAnalyticsScript(t *testing.T) {
	webFS := fstest.MapFS{
		"index.html": {Data: []byte("<!DOCTYPE html><html><head><title>App</title></head><body></body></html>")},
	}
	script := `<script defer src="/script.js" data-website-id="test-123"></script>`
	srv := server.New(server.Config{WebFS: webFS, AnalyticsScript: script})

	rec := executeRequest(srv, http.MethodGet, "/")
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(body, script) {
		t.Errorf("expected analytics script in response body, got %q", body)
	}
	if !strings.Contains(body, script+"\n</head>") {
		t.Errorf("expected analytics script before </head>, got %q", body)
	}
}

func TestSPAOmitsAnalyticsScriptWhenEmpty(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/")

	body := rec.Body.String()
	if strings.Contains(body, "data-website-id") {
		t.Errorf("expected no analytics script when not configured, got %q", body)
	}
}

func TestSPAInjectsAnalyticsScriptOnFallbackRoutes(t *testing.T) {
	webFS := fstest.MapFS{
		"index.html": {Data: []byte("<!DOCTYPE html><html><head><title>App</title></head><body></body></html>")},
	}
	script := `<script defer src="/script.js" data-website-id="test-123"></script>`
	srv := server.New(server.Config{WebFS: webFS, AnalyticsScript: script})

	rec := executeRequest(srv, http.MethodGet, "/settings/profile")
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(body, script) {
		t.Errorf("expected analytics script on SPA fallback route, got %q", body)
	}
}

// --- Route Registration (no SPA FS) ---

func TestUnknownRouteReturns404WithoutSPA(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/unknown")

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown route without SPA, got %d", rec.Code)
	}
}

func TestHealthEndpointWrongMethodReturnsMethodNotAllowed(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodPost, "/api/health")

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405 for POST /api/health, got %d", rec.Code)
	}
}

// --- API Docs toggle ---

func TestDocsDisabledByDefault(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/api/docs")
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for /api/docs when disabled, got %d", rec.Code)
	}

	rec = executeRequest(srv, http.MethodGet, "/api/docs/openapi.yaml")
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for /api/docs/openapi.yaml when disabled, got %d", rec.Code)
	}
}

func TestDocsEnabledWhenConfigured(t *testing.T) {
	srv := server.New(server.Config{EnableDocs: true})

	rec := executeRequest(srv, http.MethodGet, "/api/docs")
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 for /api/docs when enabled, got %d", rec.Code)
	}

	rec = executeRequest(srv, http.MethodGet, "/api/docs/openapi.yaml")
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 for /api/docs/openapi.yaml when enabled, got %d", rec.Code)
	}
}

func TestSCIMPutUserRouteRegistered(t *testing.T) {
	srv, _ := newServerWithDB(t)

	rec := executeRequest(srv, http.MethodPut, "/api/organizations/org-1/scim/v2/Users/user-1")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for registered SCIM PUT route without bearer token, got %d", rec.Code)
	}
}

// --- Robots.txt ---

func TestRobotsTxtReturnsCorrectContent(t *testing.T) {
	srv := newServerWithoutDB()
	rec := executeRequest(srv, http.MethodGet, "/robots.txt")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", rec.Code)
	}

	contentType := rec.Header().Get("Content-Type")
	if contentType != "text/plain; charset=utf-8" {
		t.Errorf("expected Content-Type text/plain, got %q", contentType)
	}

	// SR-13: share and embed pages must not be invited into search indexes.
	body := rec.Body.String()
	if strings.Contains(body, "Allow: /watch/") {
		t.Error("robots.txt must not invite crawlers to index share pages")
	}
	if strings.Contains(body, "Allow: /embed/") {
		t.Error("robots.txt must not invite crawlers to index embed pages")
	}
	if !strings.Contains(body, "Disallow: /") {
		t.Error("expected robots.txt to disallow /")
	}
}

// --- SPA does not intercept API routes ---

func TestSPADoesNotInterceptHealthEndpoint(t *testing.T) {
	srv := newServerWithSPA(testWebFS())
	rec := executeRequest(srv, http.MethodGet, "/api/health")

	if rec.Code != http.StatusOK {
		t.Errorf("expected status 200 for health endpoint with SPA, got %d", rec.Code)
	}

	expected := `{"status":"ok","registrationEnabled":false,"planBadgeEnabled":false,"version":""}`
	if rec.Body.String() != expected {
		t.Errorf("expected health JSON, got %q", rec.Body.String())
	}
}

// --- SR-03: unauthenticated watch/analytics routes were registered bare ---
//
// GET /api/watch/{t} records a view (and can notify the owner) on every call,
// and the three beacon POSTs parsed unbounded bodies, with no limiter on any of
// them. Siblings like /verify and /comments were limited all along.

func TestUnauthenticatedWatchAnalyticsRoutesAreRateLimited(t *testing.T) {
	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"watch", http.MethodGet, "/api/watch/sometoken123", ""},
		{"segments", http.MethodPost, "/api/watch/sometoken123/segments", `{"segments":[1,2,3]}`},
		{"milestone", http.MethodPost, "/api/watch/sometoken123/milestone", `{"milestone":50}`},
		{"cta-click", http.MethodPost, "/api/watch/sometoken123/cta-click", `{}`},
	}

	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			srv, _ := newServerWithDB(t)

			for i := 0; i < 60; i++ {
				rec := executeRequestWithBody(srv, route.method, route.path, route.body)
				if rec.Code == http.StatusTooManyRequests {
					return
				}
			}

			t.Errorf("expected 429 after a burst against %s %s", route.method, route.path)
		})
	}
}

func TestWatchAnalyticsBeaconsRejectOversizedBodies(t *testing.T) {
	paths := []string{
		"/api/watch/sometoken123/segments",
		"/api/watch/sometoken123/milestone",
		"/api/watch/sometoken123/cta-click",
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			srv, _ := newServerWithDB(t)

			// 1 MB of JSON; the handler decodes into a slice, so an unbounded
			// body is a memory-amplification primitive.
			oversized := `{"segments":[` + strings.Repeat("1,", 500_000) + `1]}`
			rec := executeRequestWithBody(srv, http.MethodPost, path, oversized)

			if rec.Code == http.StatusNoContent || rec.Code == http.StatusOK {
				t.Errorf("expected oversized body to be rejected, got %d", rec.Code)
			}
		})
	}
}

// --- Settings routes carry workspace context ---

// The branding handler picks its scope from the org context, and only
// organization.Middleware puts it there. Injecting that context in a handler
// test proves nothing about whether a real request ever arrives with it, so
// these drive the router the way the browser does: a bearer token plus the
// X-Organization-Id header the web client sends when a workspace is selected.
// The middleware validates the header as a uuid before querying, so these
// carry a real one.
const testRouteOrgID = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"

func newBrandingServer(t *testing.T) (*server.Server, pgxmock.PgxPoolIface, string) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}
	t.Cleanup(func() { mock.Close() })

	srv := server.New(server.Config{
		DB:              mock,
		Pinger:          &mockPinger{err: nil},
		Storage:         &mockStorage{},
		JWTSecret:       "test-secret",
		BaseURL:         "https://localhost:8080",
		BrandingEnabled: true,
	})

	token, err := auth.GenerateAccessToken("test-secret", "user-1")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return srv, mock, token
}

func expectOrgMembership(mock pgxmock.PgxPoolIface, orgID, userID, role string) {
	mock.ExpectQuery(`SELECT om.role FROM organization_members om`).
		WithArgs(orgID, userID).
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow(role))
}

func TestPutBrandingSettings_WithWorkspaceHeader_WritesOrgScopedRow(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	expectOrgMembership(mock, testRouteOrgID, "user-1", "owner")
	mock.ExpectExec(`INSERT INTO user_branding \(organization_id`).
		WithArgs(testRouteOrgID, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	req := httptest.NewRequest(http.MethodPut, "/api/settings/branding",
		strings.NewReader(`{"companyName":"Acme Inc"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", testRouteOrgID)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected %d, got %d: %s", http.StatusNoContent, rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("workspace branding did not reach the org-scoped write: %v", err)
	}
}

func TestGetBrandingSettings_WithWorkspaceHeader_ReadsOrgScopedRow(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	expectOrgMembership(mock, testRouteOrgID, "user-1", "owner")
	mock.ExpectQuery(`FROM user_branding WHERE organization_id = \$1`).
		WithArgs(testRouteOrgID).
		WillReturnError(pgx.ErrNoRows)

	req := httptest.NewRequest(http.MethodGet, "/api/settings/branding", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", testRouteOrgID)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("workspace branding did not reach the org-scoped read: %v", err)
	}
}

// Without the header the same route stays personal, so existing installs are
// untouched by mounting the middleware.
func TestPutBrandingSettings_WithoutWorkspaceHeader_StaysPersonal(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	mock.ExpectExec(`INSERT INTO user_branding \(user_id`).
		WithArgs("user-1", pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
			pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	req := httptest.NewRequest(http.MethodPut, "/api/settings/branding",
		strings.NewReader(`{"companyName":"Personal Co"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected %d, got %d: %s", http.StatusNoContent, rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("personal branding write changed: %v", err)
	}
}

// Playlists scope through orgScope and orgRowFilter exactly like videos, and
// RequireWriter only bites when the org context carries a role — so the same
// middleware gap leaves workspace playlists in personal scope and lets a viewer
// write. Same shape of test as branding, for the same reason.
func TestCreatePlaylist_WithWorkspaceHeader_WritesOrgScopedRow(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	expectOrgMembership(mock, testRouteOrgID, "user-1", "owner")
	orgScoped := testRouteOrgID
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM playlists`).
		WithArgs(&orgScoped, "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`SELECT plan FROM users|SELECT subscription_plan`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"plan"}).AddRow("pro"))
	mock.ExpectQuery(`INSERT INTO playlists`).
		WithArgs("user-1", "My List", (*string)(nil), &orgScoped).
		WillReturnRows(pgxmock.NewRows([]string{"id", "position", "created_at", "updated_at"}).
			AddRow("playlist-1", 0, time.Now(), time.Now()))

	req := httptest.NewRequest(http.MethodPost, "/api/playlists", strings.NewReader(`{"title":"My List"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", testRouteOrgID)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected %d, got %d: %s", http.StatusCreated, rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("playlist creation did not reach the workspace scope: %v", err)
	}
}

// RequireWriter is mounted on the playlist write routes but reads its role from
// the org context, so without the middleware it never fires.
func TestCreatePlaylist_AsViewer_IsRefused(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	expectOrgMembership(mock, testRouteOrgID, "user-1", "viewer")

	req := httptest.NewRequest(http.MethodPost, "/api/playlists", strings.NewReader(`{"title":"Viewer List"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", testRouteOrgID)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("a workspace viewer created a playlist: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// --- Branding preview ---

// The preview exists so the settings form stops being a guess, which only holds
// if the page it renders carries the values just typed. These drive the real
// router: an authenticated POST, then the GET the iframe would make.

// A preview is minted by one request and rendered by another, so the row has to
// outlive the process that wrote it. These helpers carry it between the two the
// way Postgres does.
type brandingPreviewRow struct {
	id       string
	branding string
}

func expectPreviewInsert(mock pgxmock.PgxPoolIface, row *brandingPreviewRow) {
	mock.ExpectExec(`INSERT INTO branding_previews`).
		WithArgs(
			pgxmock.ArgumentFunc(func(v any) bool {
				id, ok := v.(string)
				row.id = id
				return ok
			}),
			pgxmock.ArgumentFunc(func(v any) bool {
				branding, ok := v.(string)
				row.branding = branding
				return ok
			}),
			pgxmock.AnyArg(),
		).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
}

func expectPreviewSelect(mock pgxmock.PgxPoolIface, row *brandingPreviewRow) {
	mock.ExpectQuery(`SELECT branding FROM branding_previews`).
		WithArgs(pgxmock.ArgumentFunc(func(v any) bool { return v == row.id })).
		WillReturnRows(pgxmock.NewRows([]string{"branding"}).AddRow([]byte(row.branding)))
}

func expectPreviewGone(mock pgxmock.PgxPoolIface) {
	mock.ExpectQuery(`SELECT branding FROM branding_previews`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnError(pgx.ErrNoRows)
}

func expectUserPlan(mock pgxmock.PgxPoolIface, plan string) {
	mock.ExpectQuery(`SELECT subscription_plan FROM users`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"subscription_plan"}).AddRow(plan))
}

func createBrandingPreview(t *testing.T, srv *server.Server, mock pgxmock.PgxPoolIface, token, body string) (string, *brandingPreviewRow) {
	t.Helper()
	row := &brandingPreviewRow{}
	expectUserPlan(mock, "business")
	expectPreviewInsert(mock, row)

	req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create preview: expected %d, got %d: %s", http.StatusCreated, rec.Code, rec.Body.String())
	}
	var resp struct {
		PreviewURL string `json:"previewUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode preview response: %v", err)
	}
	if !strings.HasPrefix(resp.PreviewURL, "/branding/preview/") {
		t.Fatalf("unexpected preview url: %q", resp.PreviewURL)
	}
	return resp.PreviewURL, row
}

func getPreviewPage(srv *server.Server, url string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	return rec
}

func TestBrandingPreview_RendersTheSubmittedValues(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	url, row := createBrandingPreview(t, srv, mock, token,
		`{"companyName":"Unsaved Co","colorAccent":"#ff0000","footerText":"Unsaved footer"}`)
	expectPreviewSelect(mock, row)

	rec := getPreviewPage(srv, url)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview page: expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Unsaved Co", "#ff0000", "Unsaved footer"} {
		if !strings.Contains(body, want) {
			t.Errorf("preview is missing the submitted value %q", want)
		}
	}
}

// The POST and the GET are separate requests, and nothing routes them to the
// same replica. A preview held in one process's memory would be gone by the
// time the iframe asked for it.
func TestBrandingPreview_RendersOnAnotherInstance(t *testing.T) {
	minting, mock, token := newBrandingServer(t)
	rendering := server.New(server.Config{
		DB:              mock,
		Pinger:          &mockPinger{err: nil},
		Storage:         &mockStorage{},
		JWTSecret:       "test-secret",
		BaseURL:         "https://localhost:8080",
		BrandingEnabled: true,
	})

	url, row := createBrandingPreview(t, minting, mock, token, `{"companyName":"Shared Co"}`)
	expectPreviewSelect(mock, row)

	rec := getPreviewPage(rendering, url)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview page on a second instance: expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Shared Co") {
		t.Error("a preview minted by one instance did not render on another")
	}
}

// The iframe can ask for the same id more than once — a reload, a Back, a
// remount — and each one must show the page rather than an error.
func TestBrandingPreview_RendersWhileItIsLive(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	url, row := createBrandingPreview(t, srv, mock, token, `{"companyName":"Twice Co"}`)

	for i := 1; i <= 2; i++ {
		expectPreviewSelect(mock, row)
		if rec := getPreviewPage(srv, url); rec.Code != http.StatusOK {
			t.Fatalf("render %d: expected 200, got %d", i, rec.Code)
		}
	}
}

// An id that has expired or never existed lands in an iframe, where a bare
// "404 page not found" reads as a broken product rather than a lapsed preview.
func TestBrandingPreview_ExpiredIdSaysSo(t *testing.T) {
	srv, mock, _ := newBrandingServer(t)
	expectPreviewGone(mock)

	rec := getPreviewPage(srv, "/branding/preview/"+strings.Repeat("a", 64))
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for an id nobody minted, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("expected an HTML explanation, got Content-Type %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "Refresh preview") {
		t.Errorf("the expired page does not say how to get a new one: %s", rec.Body.String())
	}
}

// The preview stands in for a page with a video, a share token and a comment
// thread behind it, and has none of them. It has to hold together anyway rather
// than calling the watch API with an empty token or pointing <video> at nothing.
func TestBrandingPreview_StandsAloneWithoutAVideo(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	url, row := createBrandingPreview(t, srv, mock, token, `{"companyName":"Standalone Co"}`)
	expectPreviewSelect(mock, row)

	body := getPreviewPage(srv, url).Body.String()
	if strings.Contains(body, `<source src=""`) {
		t.Error("the preview points the player at an empty source, which fails to load")
	}
	if !strings.Contains(body, "Great walkthrough") {
		t.Error("the preview does not show sample comments, so it either asks the watch API for a token it lacks or shows nothing")
	}
}

// The preview must refuse exactly what saving refuses, or it would show a page
// the operator cannot keep.
func TestBrandingPreview_RejectsWhatSavingRejects(t *testing.T) {
	srv, _, token := newBrandingServer(t)

	for name, body := range map[string]string{
		"bad colour":       `{"colorAccent":"red"}`,
		"closing style":    `{"customCss":"</style><script>alert(1)</script>"}`,
		"css import":       `{"customCss":"@import url('//evil.example.com/x.css');"}`,
		"oversized name":   `{"companyName":"` + strings.Repeat("x", 500) + `"}`,
		"oversized footer": `{"footerText":"` + strings.Repeat("x", 5000) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// Resolving branding presigns a download URL for whatever the logo key names,
// so a key is only acceptable if this account could have uploaded it. Saving
// and previewing both hand the key to the same resolution and both refuse.
func TestBranding_RejectsALogoKeyFromAnotherAccount(t *testing.T) {
	for name, path := range map[string]string{
		"preview": "/api/settings/branding/preview",
		"save":    "/api/settings/branding",
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, token := newBrandingServer(t)
			method := http.MethodPost
			if name == "save" {
				method = http.MethodPut
			}

			for _, key := range []string{
				"branding/00000000-0000-0000-0000-000000000000/logo.png",
				"videos/00000000-0000-0000-0000-000000000000/private.webm",
			} {
				req := httptest.NewRequest(method, path, strings.NewReader(`{"logoKey":"`+key+`"}`))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)

				if rec.Code != http.StatusBadRequest {
					t.Errorf("%s with key %q: expected 400, got %d: %s", name, key, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

// The key this account did upload still has to work, or the logo would be
// unsavable.
func TestBrandingPreview_AcceptsThisAccountsOwnLogoKey(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	createBrandingPreview(t, srv, mock, token, `{"logoKey":"branding/user-1/logo.png"}`)
}

// Previewing workspace branding is editing it: the same values, the same
// resolution, the same presigned logo. A viewer the save refuses must not get a
// rendered page instead.
func TestBrandingPreview_AsViewer_IsRefused(t *testing.T) {
	srv, mock, token := newBrandingServer(t)
	expectOrgMembership(mock, testRouteOrgID, "user-1", "viewer")

	req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview",
		strings.NewReader(`{"companyName":"Not Yours"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", testRouteOrgID)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("a workspace viewer previewed workspace branding: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// A preview that cannot be read is not the same as one that has lapsed. Telling
// an operator to refresh a preview, over and over, hides an outage or a
// migration that never ran.
func TestBrandingPreview_DatabaseFailureIsNotAnExpiredPreview(t *testing.T) {
	srv, mock, _ := newBrandingServer(t)
	mock.ExpectQuery(`SELECT branding FROM branding_previews`).
		WithArgs(pgxmock.AnyArg()).
		WillReturnError(errors.New("connection refused"))

	rec := getPreviewPage(srv, "/branding/preview/"+strings.Repeat("a", 64))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("a broken database was reported as an expired preview: got %d", rec.Code)
	}
}

// Ids are 32 random bytes in hex and nothing else. Anything that is not one
// could not have been minted here, so it is refused before it reaches Postgres:
// the route is unauthenticated, and answering strangers with queries is how an
// unauthenticated route becomes a lever.
func TestBrandingPreview_MalformedIdNeverReachesTheDatabase(t *testing.T) {
	for name, id := range map[string]string{
		"too short":    "abc123",
		"not hex":      strings.Repeat("z", 64),
		"far too long": strings.Repeat("a", 4096),
	} {
		t.Run(name, func(t *testing.T) {
			srv, mock, _ := newBrandingServer(t)

			rec := getPreviewPage(srv, "/branding/preview/"+id)
			if rec.Code != http.StatusNotFound {
				t.Errorf("expected 404 for an id nobody could have minted, got %d", rec.Code)
			}
			// No expectation was set: had the handler queried, pgxmock would
			// have failed the call and the handler would have answered 500.
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("unexpected database traffic: %v", err)
			}
		})
	}
}

// The footer is the one line branding cannot remove on a free plan, so a
// preview that quietly assumes a paid one is previewing somebody else's page.
func TestBrandingPreview_FooterFollowsTheAccountsPlan(t *testing.T) {
	for plan, wantAttribution := range map[string]bool{
		"free":     true,
		"business": false,
	} {
		t.Run(plan, func(t *testing.T) {
			srv, mock, token := newBrandingServer(t)
			row := &brandingPreviewRow{}
			expectUserPlan(mock, plan)
			expectPreviewInsert(mock, row)

			req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview",
				strings.NewReader(`{"footerText":"Acme Inc"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create preview: got %d: %s", rec.Code, rec.Body.String())
			}

			expectPreviewSelect(mock, row)
			body := getPreviewPage(srv, "/branding/preview/"+row.id).Body.String()

			if !strings.Contains(body, "Acme Inc") {
				t.Fatal("the preview dropped the footer text it was given")
			}
			if got := strings.Contains(body, "Sent with SendRec"); got != wantAttribution {
				t.Errorf("on the %s plan: attribution footer present = %v, want %v", plan, got, wantAttribution)
			}
		})
	}
}

// Comment mode belongs to a video, and a preview stands for no video in
// particular. It shows the thread at its fullest so that every part of it an
// operator can style is on screen.
func TestBrandingPreview_ShowsTheWholeCommentForm(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	url, row := createBrandingPreview(t, srv, mock, token, `{"companyName":"Form Co"}`)
	expectPreviewSelect(mock, row)

	body := getPreviewPage(srv, url).Body.String()
	for _, want := range []string{`id="comment-name"`, `id="comment-email"`, `id="comment-submit"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the preview leaves %s out of the comment form, so it cannot be styled from what is on screen", want)
		}
	}
}

// The plan decides whether the page carries attribution the operator cannot
// style away. Both plan helpers answer "free" when the query fails, so taking
// that answer would bake the wrong footer into a row that then renders for
// minutes. A preview nobody can trust is worse than one that did not build.
func TestBrandingPreview_PlanLookupFailureDoesNotBecomeAFreePlan(t *testing.T) {
	srv, mock, token := newBrandingServer(t)
	mock.ExpectQuery(`SELECT subscription_plan FROM users`).
		WithArgs("user-1").
		WillReturnError(errors.New("connection refused"))
	// Offered, and expected to go unused: reaching it means a row was written
	// from a plan nobody could read.
	row := &brandingPreviewRow{}
	expectPreviewInsert(mock, row)

	req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview",
		strings.NewReader(`{"footerText":"Acme Inc"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("a failed plan lookup was answered with a preview: got %d: %s", rec.Code, rec.Body.String())
	}
	if row.id != "" {
		t.Error("a preview row was written from a guessed plan")
	}
}

// Seek markers are placed against the video's duration, and a preview has no
// video to read one from. Without a stand-in every marker collapses onto the
// end of the bar, so the accent colour the operator is choosing never shows
// where it will actually sit.
func TestBrandingPreview_PlacesSeekMarkersAgainstADuration(t *testing.T) {
	srv, mock, token := newBrandingServer(t)

	url, row := createBrandingPreview(t, srv, mock, token, `{"companyName":"Marker Co"}`)
	expectPreviewSelect(mock, row)

	body := getPreviewPage(srv, url).Body.String()
	if strings.Contains(body, "var previewDuration = 0") {
		t.Error("the preview has no duration to place markers against")
	}
	if !strings.Contains(body, "renderMarkers(previewComments)") {
		t.Error("the preview never draws the seek markers its sample thread would produce")
	}
}

func TestBrandingPreview_RequiresAuthentication(t *testing.T) {
	srv, _, _ := newBrandingServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/settings/branding/preview",
		strings.NewReader(`{"companyName":"Anon Co"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without a token, got %d", rec.Code)
	}
}

// Settings → Delete account calls DELETE /api/user, which used to answer 405
// because no handler was registered for it.
func TestDeleteAccountRouteIsRegistered(t *testing.T) {
	srv, mock := newServerWithDB(t)

	token, err := auth.GenerateAccessToken("test-secret", "user-1")
	if err != nil {
		t.Fatalf("failed to generate access token: %v", err)
	}

	mock.ExpectQuery(`SELECT o.name FROM organizations o`).
		WithArgs("user-1").
		WillReturnError(errors.New("stop here"))

	req := httptest.NewRequest(http.MethodDelete, "/api/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code == http.StatusMethodNotAllowed {
		t.Fatal("DELETE /api/user is still not registered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("DELETE /api/user did not reach DeleteAccount: %v", err)
	}
}

func TestGenericOIDCProviderIsListedWithDisplayName(t *testing.T) {
	var issuer string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 issuer,
			"authorization_endpoint": issuer + "/authorize",
			"token_endpoint":         issuer + "/token",
			"jwks_uri":               issuer + "/jwks",
		})
	}))
	defer idp.Close()
	issuer = idp.URL

	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}
	defer mock.Close()

	srv := server.New(server.Config{
		DB:               mock,
		Pinger:           &mockPinger{},
		Storage:          &mockStorage{},
		JWTSecret:        "test-secret",
		BaseURL:          "https://localhost:8080",
		OIDCIssuerURL:    issuer,
		OIDCClientID:     "sendrec",
		OIDCClientSecret: "secret",
		OIDCDisplayName:  "Authentik",
	})

	rec := executeRequest(srv, http.MethodGet, "/api/auth/sso/providers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp struct {
		Providers    []string          `json:"providers"`
		DisplayNames map[string]string `json:"displayNames"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Providers) != 1 || resp.Providers[0] != "oidc" {
		t.Errorf("providers = %v, want [oidc]", resp.Providers)
	}
	if resp.DisplayNames["oidc"] != "Authentik" {
		t.Errorf("displayNames = %v, want oidc: Authentik", resp.DisplayNames)
	}

	rec = executeRequest(srv, http.MethodGet, "/api/auth/sso/oidc")
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "redirect_uri=https%3A%2F%2Flocalhost%3A8080%2Fapi%2Fauth%2Fsso%2Foidc%2Fcallback") {
		t.Errorf("Location = %q, want the oidc callback as redirect_uri", loc)
	}
}

// server.New hands the email client to billing through a type assertion, so a
// drifted signature would silently stop the invoice-email notice.
var _ billing.InvoiceEmailNotifier = (*email.Client)(nil)
