package sso

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v6"
	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/integration"
	"github.com/sendrec/sendrec/internal/validate"
)

const testJWTSecret = "test-sso-jwt-secret"
const testBaseURL = "http://localhost:3000"

// mockProvider is a test double that satisfies the Provider interface.
type mockProvider struct {
	authURL  string
	userInfo *UserInfo
	err      error
}

func (m *mockProvider) AuthURL(state string) string {
	return m.authURL + "?state=" + state
}

func (m *mockProvider) Exchange(_ context.Context, _ string) (*UserInfo, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.userInfo, nil
}

func newTestHandler(t *testing.T) (*Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("create pgxmock pool: %v", err)
	}
	handler := NewHandler(mock, testJWTSecret, testBaseURL, false, nil)
	return handler, mock
}

// callWithChiParam makes a request through a chi router so that
// chi.URLParam("provider") is populated.
func callWithChiParam(handler http.HandlerFunc, method, path, paramName, paramValue string, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(paramName, paramValue)
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
	handler.ServeHTTP(rec, r)
	return rec
}

// jsonEscape encodes a string as a JSON-safe value (with surrounding quotes).
func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func strPtr(s string) *string {
	return &s
}

func TestProviders_ReturnsEnabledList(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{authURL: "https://github.com/login"})
	handler.RegisterProvider("google", &mockProvider{authURL: "https://accounts.google.com"})

	req := httptest.NewRequest(http.MethodGet, "/api/sso/providers", nil)
	rec := httptest.NewRecorder()
	handler.Providers(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp providersResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(resp.Providers) != 2 {
		t.Fatalf("providers count = %d, want 2", len(resp.Providers))
	}

	providers := make(map[string]bool)
	for _, p := range resp.Providers {
		providers[p] = true
	}
	if !providers["github"] || !providers["google"] {
		t.Errorf("providers = %v, want github and google", resp.Providers)
	}
}

func TestInitiateSSO_RedirectsToProvider(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{authURL: "https://github.com/login/oauth/authorize"})

	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/initiate", nil)
	rec := callWithChiParam(handler.Initiate, http.MethodGet, "/api/sso/{provider}/initiate", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if location == "" {
		t.Fatal("Location header is empty")
	}
	if len(location) < 10 {
		t.Fatalf("Location = %q, want a valid URL", location)
	}

	// Verify the sso_state cookie was set.
	cookies := rec.Result().Cookies()
	var stateCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == "sso_state" {
			stateCookie = c
			break
		}
	}
	if stateCookie == nil {
		t.Fatal("sso_state cookie not set")
	}
	if stateCookie.MaxAge != 300 {
		t.Errorf("sso_state MaxAge = %d, want 300", stateCookie.MaxAge)
	}
	if !stateCookie.HttpOnly {
		t.Error("sso_state cookie should be HttpOnly")
	}
}

func TestInitiateSSO_UnknownProvider(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/sso/unknown/initiate", nil)
	rec := callWithChiParam(handler.Initiate, http.MethodGet, "/api/sso/{provider}/initiate", "provider", "unknown", req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestCallback_NewUser_CreatesAccount(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{
		authURL: "https://github.com/login",
		userInfo: &UserInfo{
			ExternalID: "gh-12345",
			Email:      "newuser@example.com",
			Name:       "New User",
		},
	})

	// Step 1: external identity lookup -- not found
	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("github", "gh-12345").
		WillReturnError(pgx.ErrNoRows)

	// Step 2: user lookup by email -- not found
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("newuser@example.com").
		WillReturnError(pgx.ErrNoRows)

	// Step 3: create user
	mock.ExpectQuery(`INSERT INTO users`).
		WithArgs("newuser@example.com", "", "New User").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("user-uuid-1"))

	// Step 4: create external identity
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-uuid-1", "github", "gh-12345", "newuser@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// Step 5: issue tokens (insert refresh token)
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-uuid-1", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "valid-state-12345"
	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if location == "" {
		t.Fatal("Location header is empty")
	}

	// Verify it redirects to /login?sso_token=...
	if !strings.Contains(location, "/login?sso_token=") {
		t.Fatalf("Location = %q, want to contain /login?sso_token=", location)
	}

	// Verify refresh token cookie was set.
	var refreshCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "refresh_token" && c.Value != "" {
			refreshCookie = c
			break
		}
	}
	if refreshCookie == nil {
		t.Fatal("refresh_token cookie not set")
	}

	// Verify the access token in the redirect URL is valid.
	parsed, parseErr := url.Parse(location)
	if parseErr != nil {
		t.Fatalf("parse location URL: %v", parseErr)
	}
	accessToken := parsed.Query().Get("sso_token")
	claims, err := auth.ValidateToken(testJWTSecret, accessToken)
	if err != nil {
		t.Fatalf("access token validation failed: %v", err)
	}
	if claims.UserID != "user-uuid-1" {
		t.Errorf("claims.UserID = %q, want %q", claims.UserID, "user-uuid-1")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// maxLenArg matches any string whose byte length is at most n.
type maxLenArg int

func (m maxLenArg) Match(v interface{}) bool {
	s, ok := v.(string)
	return ok && len(s) <= int(m)
}

// SR-10 (SSO path): a hostile or misconfigured IdP returning a giant display
// name must not land unbounded in the DB. SSO clamps rather than rejects (a
// reject would block login over a cosmetic field), so the stored name stays
// within the app-wide cap.
func TestResolveUser_ClampsOverlongName(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	longName := strings.Repeat("x", 60000)

	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("github", "gh-1").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("big@example.com").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`INSERT INTO users`).
		WithArgs("big@example.com", "", maxLenArg(validate.MaxNameLength)).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("user-uuid-1"))
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-uuid-1", "github", "gh-1", "big@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	userID, err := handler.resolveUser(context.Background(), "github", &UserInfo{
		ExternalID: "gh-1",
		Email:      "big@example.com",
		Name:       longName,
	}, true)
	if err != nil {
		t.Fatalf("resolveUser: %v", err)
	}
	if userID != "user-uuid-1" {
		t.Errorf("userID = %q, want user-uuid-1", userID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("name was not clamped to the app-wide cap: %v", err)
	}
}

func TestCallback_ExistingIdentity_SignsIn(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{
		authURL: "https://github.com/login",
		userInfo: &UserInfo{
			ExternalID: "gh-existing",
			Email:      "existing@example.com",
			Name:       "Existing User",
		},
	})

	// External identity found
	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("github", "gh-existing").
		WillReturnRows(pgxmock.NewRows([]string{"user_id"}).AddRow("user-uuid-existing"))

	// Issue tokens
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-uuid-existing", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "valid-state-existing"
	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "/login?sso_token=") {
		t.Fatalf("Location = %q, want /login?sso_token=", location)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCallback_ExistingVerifiedUser_LinksIdentity(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("google", &mockProvider{
		authURL: "https://accounts.google.com",
		userInfo: &UserInfo{
			ExternalID: "google-456",
			Email:      "verified@example.com",
			Name:       "Verified User",
		},
	})

	// External identity not found
	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("google", "google-456").
		WillReturnError(pgx.ErrNoRows)

	// User exists and is verified
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("verified@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"id", "email_verified"}).AddRow("user-uuid-verified", true))

	// Link identity
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-uuid-verified", "google", "google-456", "verified@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// Issue tokens
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-uuid-verified", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "valid-state-link"
	req := httptest.NewRequest(http.MethodGet, "/api/sso/google/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "google", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "/login?sso_token=") {
		t.Fatalf("Location = %q, want /login?sso_token=", location)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCallback_UnverifiedUser_RejectsLink(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{
		authURL: "https://github.com/login",
		userInfo: &UserInfo{
			ExternalID: "gh-unverified",
			Email:      "unverified@example.com",
			Name:       "Unverified User",
		},
	})

	// External identity not found
	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("github", "gh-unverified").
		WillReturnError(pgx.ErrNoRows)

	// User exists but is NOT verified
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("unverified@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"id", "email_verified"}).AddRow("user-uuid-unverified", false))

	state := "valid-state-unverified"
	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error= in redirect", location)
	}
	if !strings.Contains(location, "email+not+verified") && !strings.Contains(location, "email%20not%20verified") {
		t.Fatalf("Location = %q, want 'email not verified' error", location)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCallback_StateMismatch_RejectsRequest(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{authURL: "https://github.com/login"})

	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=auth-code&state=wrong-state", nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: "correct-state"})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error= in redirect", location)
	}
}

func TestCallback_MissingStateCookie_RejectsRequest(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("github", &mockProvider{authURL: "https://github.com/login"})

	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=auth-code&state=some-state", nil)
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error= in redirect", location)
	}
}

// --- Task 6: Workspace SSO Config CRUD Tests ---

var testEncryptionKey = integration.DeriveKey("test-encryption-secret")

func newTestHandlerWithKey(t *testing.T) (*Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("create pgxmock pool: %v", err)
	}
	handler := NewHandler(mock, testJWTSecret, testBaseURL, false, testEncryptionKey)
	return handler, mock
}

func requestWithOrg(r *http.Request, orgID, role string) *http.Request {
	ctx := auth.ContextWithUserID(r.Context(), "user-1")
	ctx = auth.ContextWithOrg(ctx, orgID, role)
	// Set chi URL params for handlers that use chi.URLParam
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", orgID)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	return r.WithContext(ctx)
}

func TestSaveConfig_Success(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("admin"))

	mock.ExpectExec(`INSERT INTO organization_sso_configs`).
		WithArgs("org-1", "https://accounts.google.com", "client-123", pgxmock.AnyArg(), false).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	body := `{"issuerUrl":"https://accounts.google.com","clientId":"client-123","clientSecret":"secret-456","enforceSso":false}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("status = %q, want %q", resp["status"], "ok")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSaveConfig_RequiresOrgContext(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("", "").
		WillReturnError(pgx.ErrNoRows)

	body := `{"issuerUrl":"https://example.com","clientId":"id","clientSecret":"secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	// No org context set.

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestSaveConfig_RequiresAdmin(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("member"))

	body := `{"issuerUrl":"https://example.com","clientId":"id","clientSecret":"secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "member")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestGetConfig_Success(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT provider, issuer_url, client_id, enforce_sso`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"provider", "issuer_url", "client_id", "enforce_sso", "saml_metadata_url", "saml_entity_id", "saml_sso_url"}).
			AddRow("oidc", strPtr("https://accounts.google.com"), strPtr("client-123"), true, nil, nil, nil))

	req := httptest.NewRequest(http.MethodGet, "/api/sso/config", nil)
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.GetConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp ssoConfigResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !resp.Configured {
		t.Error("configured = false, want true")
	}
	if resp.Provider != "oidc" {
		t.Errorf("provider = %q, want %q", resp.Provider, "oidc")
	}
	if resp.IssuerURL != "https://accounts.google.com" {
		t.Errorf("issuer_url = %q, want %q", resp.IssuerURL, "https://accounts.google.com")
	}
	if resp.ClientID != "client-123" {
		t.Errorf("client_id = %q, want %q", resp.ClientID, "client-123")
	}
	if resp.ClientSecret != "******" {
		t.Errorf("client_secret = %q, want %q", resp.ClientSecret, "******")
	}
	if !resp.EnforceSSO {
		t.Error("enforce_sso = false, want true")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestGetConfig_NotConfigured(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT provider, issuer_url, client_id, enforce_sso`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrNoRows)

	req := httptest.NewRequest(http.MethodGet, "/api/sso/config", nil)
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.GetConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp ssoConfigResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.Configured {
		t.Error("configured = true, want false")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestGetConfig_SAML(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT provider, issuer_url, client_id, enforce_sso`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"provider", "issuer_url", "client_id", "enforce_sso", "saml_metadata_url", "saml_entity_id", "saml_sso_url"}).
			AddRow("saml", nil, nil, false, strPtr("https://idp.example.com/metadata"), strPtr("https://idp.example.com"), strPtr("https://idp.example.com/sso")))

	req := httptest.NewRequest(http.MethodGet, "/api/sso/config", nil)
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.GetConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp ssoConfigResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !resp.Configured {
		t.Error("configured = false, want true")
	}
	if resp.Provider != "saml" {
		t.Errorf("provider = %q, want %q", resp.Provider, "saml")
	}
	if resp.SAMLMetadataURL != "https://idp.example.com/metadata" {
		t.Errorf("samlMetadataUrl = %q, want %q", resp.SAMLMetadataURL, "https://idp.example.com/metadata")
	}
	if resp.SAMLEntityID != "https://idp.example.com" {
		t.Errorf("samlEntityId = %q, want %q", resp.SAMLEntityID, "https://idp.example.com")
	}
	if resp.SAMLSSOURL != "https://idp.example.com/sso" {
		t.Errorf("samlSsoUrl = %q, want %q", resp.SAMLSSOURL, "https://idp.example.com/sso")
	}
	if resp.SPMetadataURL != testBaseURL+"/api/auth/saml/org-1/metadata" {
		t.Errorf("spMetadataUrl = %q, want %q", resp.SPMetadataURL, testBaseURL+"/api/auth/saml/org-1/metadata")
	}
	// OIDC fields should be empty for SAML config.
	if resp.IssuerURL != "" {
		t.Errorf("issuerUrl = %q, want empty", resp.IssuerURL)
	}
	if resp.ClientSecret != "" {
		t.Errorf("clientSecret = %q, want empty", resp.ClientSecret)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestDeleteConfig_Success(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("owner"))

	mock.ExpectExec(`DELETE FROM organization_sso_configs WHERE organization_id`).
		WithArgs("org-1").
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	req := httptest.NewRequest(http.MethodDelete, "/api/sso/config", nil)
	req = requestWithOrg(req, "org-1", "owner")

	rec := httptest.NewRecorder()
	handler.DeleteConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("status = %q, want %q", resp["status"], "ok")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestDeleteConfig_RequiresOwner(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("admin"))

	req := httptest.NewRequest(http.MethodDelete, "/api/sso/config", nil)
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.DeleteConfig(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestInitiateOrgSSO_NoEmail(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/sso/org/initiate", nil)

	rec := httptest.NewRecorder()
	handler.InitiateOrgSSO(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestInitiateOrgSSO_NoConfig(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT o.id, c.provider, c.issuer_url, c.client_id, c.client_secret_encrypted`).
		WithArgs("user@example.com").
		WillReturnError(pgx.ErrNoRows)

	req := httptest.NewRequest(http.MethodGet, "/api/sso/org/initiate?email=user@example.com", nil)

	rec := httptest.NewRecorder()
	handler.InitiateOrgSSO(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestInitiateOrgSSO_SAML(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	// Parse the test metadata to get a valid certificate for the mock row.
	samlCfg, err := ParseSAMLMetadataFromXML([]byte(testSAMLMetadataXML))
	if err != nil {
		t.Fatalf("parse test metadata: %v", err)
	}

	entityID := samlCfg.EntityID
	ssoURL := samlCfg.SSOURL
	cert := samlCfg.Certificate
	mock.ExpectQuery(`SELECT o.id, c.provider, c.issuer_url, c.client_id, c.client_secret_encrypted`).
		WithArgs("user@example.com").
		WillReturnRows(pgxmock.NewRows([]string{
			"id", "provider", "issuer_url", "client_id", "client_secret_encrypted",
			"saml_entity_id", "saml_sso_url", "saml_certificate",
		}).AddRow("org-1", "saml", (*string)(nil), (*string)(nil), (*string)(nil),
			&entityID, &ssoURL, &cert))

	req := httptest.NewRequest(http.MethodGet, "/api/sso/org/initiate?email=user@example.com", nil)
	rec := httptest.NewRecorder()
	handler.InitiateOrgSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusFound, rec.Body.String())
	}

	location := rec.Header().Get("Location")
	if !strings.Contains(location, samlCfg.SSOURL) {
		t.Fatalf("Location = %q, want to contain IdP SSO URL %q", location, samlCfg.SSOURL)
	}

	// Verify the sso_state cookie was set with SameSite=None and contains state|requestID.
	var foundStateCookie bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sso_state" {
			foundStateCookie = true
			if c.SameSite != http.SameSiteNoneMode {
				t.Errorf("sso_state cookie SameSite = %d, want SameSiteNoneMode (%d)", c.SameSite, http.SameSiteNoneMode)
			}
			if !c.Secure {
				t.Error("sso_state cookie Secure = false, want true")
			}
			parts := strings.SplitN(c.Value, "|", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				t.Errorf("sso_state cookie value = %q, want 'state|requestID' format", c.Value)
			}
		}
	}
	if !foundStateCookie {
		t.Error("sso_state cookie not set")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- Task 9: Connected Accounts API Tests ---

func TestListIdentities_Success(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT password FROM users WHERE id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"password"}).AddRow("$2a$10$hashed"))

	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT provider, external_id, email, created_at FROM external_identities WHERE user_id = \$1 AND provider NOT LIKE 'scim:%' ORDER BY created_at`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"provider", "external_id", "email", "created_at"}).
			AddRow("github", "gh-123", "user@example.com", createdAt).
			AddRow("google", "ggl-456", "user@example.com", createdAt))

	req := httptest.NewRequest(http.MethodGet, "/api/sso/identities", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	handler.ListIdentities(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Identities  []identityResponse `json:"identities"`
		HasPassword bool               `json:"hasPassword"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(resp.Identities) != 2 {
		t.Fatalf("identities count = %d, want 2", len(resp.Identities))
	}
	if resp.Identities[0].Provider != "github" {
		t.Errorf("first provider = %q, want %q", resp.Identities[0].Provider, "github")
	}
	if resp.Identities[1].Provider != "google" {
		t.Errorf("second provider = %q, want %q", resp.Identities[1].Provider, "google")
	}
	if !resp.HasPassword {
		t.Error("expected hasPassword = true")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUnlinkIdentity_Success(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	// User has a password set.
	mock.ExpectQuery(`SELECT password FROM users WHERE id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"password"}).AddRow("$2a$10$hashed"))

	// Count identities = 2.
	mock.ExpectQuery(`SELECT count\(\*\) FROM external_identities WHERE user_id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(2))

	// Delete the identity.
	mock.ExpectExec(`DELETE FROM external_identities WHERE user_id = \$1 AND provider = \$2`).
		WithArgs("user-1", "github").
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	req := httptest.NewRequest(http.MethodDelete, "/api/sso/identities/github", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)
	rec := callWithChiParam(handler.UnlinkIdentity, http.MethodDelete, "/api/sso/identities/{provider}", "provider", "github", req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("status = %q, want %q", resp["status"], "ok")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUnlinkIdentity_BlocksLastIdentityNoPassword(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	// User has NO password set (empty string).
	mock.ExpectQuery(`SELECT password FROM users WHERE id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"password"}).AddRow(""))

	// Count identities = 1 (last one).
	mock.ExpectQuery(`SELECT count\(\*\) FROM external_identities WHERE user_id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(1))

	req := httptest.NewRequest(http.MethodDelete, "/api/sso/identities/github", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)
	rec := callWithChiParam(handler.UnlinkIdentity, http.MethodDelete, "/api/sso/identities/{provider}", "provider", "github", req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	// Verify the error message mentions the constraint.
	var errResp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if !strings.Contains(errResp["error"], "cannot unlink last identity") {
		t.Errorf("error = %q, want to contain %q", errResp["error"], "cannot unlink last identity")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- OrgCallback Tests ---

func TestOrgCallback_ErrorParam_Redirects(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?error=access_denied&error_description=User+cancelled", nil)
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error= in redirect", location)
	}
	if !strings.Contains(location, "cancelled") {
		t.Fatalf("Location = %q, want error description containing 'cancelled'", location)
	}
}

func TestOrgCallback_ErrorParam_DefaultDescription(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?error=access_denied", nil)
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "denied") {
		t.Fatalf("Location = %q, want 'denied' in error", location)
	}
}

func TestOrgCallback_MissingStateCookie(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state=some-state", nil)
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgCallback_MissingOrgCookie(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state=valid-state", nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: "valid-state"})
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgCallback_StateMismatch(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state=wrong-state", nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: "correct-state"})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: "org-1"})
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgCallback_MissingCode(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	state := "valid-state-no-code"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: "org-1"})
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgCallback_ConfigNotFound(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT issuer_url, client_id, client_secret_encrypted FROM organization_sso_configs`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrNoRows)

	state := "valid-state-no-config"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: "org-1"})
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestOrgCallback_ClearsStateCookies(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT issuer_url, client_id, client_secret_encrypted FROM organization_sso_configs`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrNoRows)

	state := "valid-state-cookies"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: "org-1"})
	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	var stateCleared, orgCleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sso_state" && c.MaxAge < 0 {
			stateCleared = true
		}
		if c.Name == "sso_org" && c.MaxAge < 0 {
			orgCleared = true
		}
	}
	if !stateCleared {
		t.Error("sso_state cookie was not cleared")
	}
	if !orgCleared {
		t.Error("sso_org cookie was not cleared")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- Additional SSO Config Tests ---

// --- OrgSAMLCallback Tests ---

func TestOrgSAMLCallback_MissingStateCookie(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	body := "SAMLResponse=dGVzdA==&RelayState=some-state"
	req := httptest.NewRequest(http.MethodPost, "/api/auth/saml/org-1/acs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.OrgSAMLCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgSAMLCallback_StateMismatch(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	body := "SAMLResponse=dGVzdA==&RelayState=wrong-state"
	req := httptest.NewRequest(http.MethodPost, "/api/auth/saml/org-1/acs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: "correct-state"})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.OrgSAMLCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
}

func TestOrgSAMLCallback_ConfigNotFound(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT provider, saml_entity_id, saml_sso_url, saml_certificate`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrNoRows)

	state := "valid-saml-state"
	body := "SAMLResponse=dGVzdA==&RelayState=" + state
	req := httptest.NewRequest(http.MethodPost, "/api/auth/saml/org-1/acs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.OrgSAMLCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestOrgSAMLCallback_NotSAMLConfig(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT provider, saml_entity_id, saml_sso_url, saml_certificate`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"provider", "saml_entity_id", "saml_sso_url", "saml_certificate"}).
			AddRow("oidc", nil, nil, nil))

	state := "valid-saml-state"
	body := "SAMLResponse=dGVzdA==&RelayState=" + state
	req := httptest.NewRequest(http.MethodPost, "/api/auth/saml/org-1/acs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.OrgSAMLCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	location := rec.Header().Get("Location")
	if !strings.Contains(location, "sso_error=") {
		t.Fatalf("Location = %q, want sso_error=", location)
	}
	if !strings.Contains(location, "not+SAML") || !strings.Contains(location, "not%20SAML") {
		// Check for either URL encoding form.
		if !strings.Contains(location, "not+SAML") && !strings.Contains(location, "not%20SAML") {
			t.Fatalf("Location = %q, want 'not SAML' in error", location)
		}
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- SPMetadata Tests ---

func TestSPMetadata_ReturnsXML(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	// Parse test metadata to get the certificate.
	cfg, err := ParseSAMLMetadataFromXML([]byte(testSAMLMetadataXML))
	if err != nil {
		t.Fatalf("parse test metadata: %v", err)
	}

	mock.ExpectQuery(`SELECT saml_entity_id, saml_sso_url, saml_certificate`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"saml_entity_id", "saml_sso_url", "saml_certificate"}).
			AddRow(strPtr(cfg.EntityID), strPtr(cfg.SSOURL), strPtr(cfg.Certificate)))

	req := httptest.NewRequest(http.MethodGet, "/api/auth/saml/org-1/metadata", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.SPMetadata(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	contentType := rec.Header().Get("Content-Type")
	if contentType != "application/samlmetadata+xml" {
		t.Errorf("Content-Type = %q, want %q", contentType, "application/samlmetadata+xml")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "EntityDescriptor") {
		t.Errorf("response body does not contain EntityDescriptor: %s", body[:min(200, len(body))])
	}
	if !strings.Contains(body, "AssertionConsumerService") {
		t.Errorf("response body does not contain AssertionConsumerService: %s", body[:min(200, len(body))])
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSPMetadata_NotFound(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT saml_entity_id, saml_sso_url, saml_certificate`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrNoRows)

	req := httptest.NewRequest(http.MethodGet, "/api/auth/saml/org-1/metadata", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("orgId", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	rec := httptest.NewRecorder()
	handler.SPMetadata(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSaveConfig_WithEnforcement(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("owner"))

	mock.ExpectExec(`INSERT INTO organization_sso_configs`).
		WithArgs("org-1", "https://login.microsoftonline.com/tenant/v2.0", "ms-client", pgxmock.AnyArg(), true).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	body := `{"issuerUrl":"https://login.microsoftonline.com/tenant/v2.0","clientId":"ms-client","clientSecret":"ms-secret","enforceSso":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "owner")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSaveConfig_ViewerBlocked(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("viewer"))

	body := `{"issuerUrl":"https://example.com","clientId":"id","clientSecret":"secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "viewer")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestSaveConfig_SAML_MetadataXML(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("admin"))

	mock.ExpectExec(`INSERT INTO organization_sso_configs`).
		WithArgs("org-1", false, "", "https://idp.example.com", "https://idp.example.com/sso", pgxmock.AnyArg(), testSAMLMetadataXML).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	body := `{"provider":"saml","samlMetadataXml":` + jsonEscape(testSAMLMetadataXML) + `}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "ok" {
		t.Errorf("status = %q, want %q", resp["status"], "ok")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSaveConfig_SAML_MissingMetadata(t *testing.T) {
	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT role FROM organization_members`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow("admin"))

	body := `{"provider":"saml"}`
	req := httptest.NewRequest(http.MethodPost, "/api/sso/config", strings.NewReader(body))
	req = requestWithOrg(req, "org-1", "admin")

	rec := httptest.NewRecorder()
	handler.SaveConfig(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestOrgCallback_Success(t *testing.T) {
	allowPrivateIssuers(t)
	server, _ := newOIDCTestServer(t)
	defer server.Close()

	handler, mock := newTestHandlerWithKey(t)
	defer mock.Close()

	encryptedSecret, err := integration.Encrypt(testEncryptionKey, "test-client-secret")
	if err != nil {
		t.Fatalf("encrypt client secret: %v", err)
	}

	// Load SSO config for the organization (columns are nullable since migration 000056).
	issuerURL := server.URL
	clientID := "test-client-id"
	mock.ExpectQuery(`SELECT issuer_url, client_id, client_secret_encrypted FROM organization_sso_configs`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"issuer_url", "client_id", "client_secret_encrypted"}).
			AddRow(&issuerURL, &clientID, &encryptedSecret))

	// resolveUser: external identity lookup -- not found.
	mock.ExpectQuery(`SELECT user_id FROM external_identities WHERE provider = \$1 AND external_id = \$2`).
		WithArgs("org-1", "oidc-user-123").
		WillReturnError(pgx.ErrNoRows)

	// resolveUser: user lookup by email -- not found.
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("oidc@example.com").
		WillReturnError(pgx.ErrNoRows)

	// resolveUser: create user.
	mock.ExpectQuery(`INSERT INTO users`).
		WithArgs("oidc@example.com", "", "OIDC User").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("user-uuid-sso"))

	// resolveUser: create external identity.
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-uuid-sso", "org-1", "oidc-user-123", "oidc@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// Auto-add user as organization member.
	mock.ExpectExec(`INSERT INTO organization_members`).
		WithArgs("org-1", "user-uuid-sso").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// issueTokens: insert refresh token.
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-uuid-sso", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "valid-org-state-12345"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=auth-code&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: "org-1"})

	rec := httptest.NewRecorder()
	handler.OrgCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusFound, rec.Body.String())
	}

	location := rec.Header().Get("Location")
	if location == "" {
		t.Fatal("Location header is empty")
	}

	if !strings.Contains(location, "/login?sso_token=") {
		t.Fatalf("Location = %q, want to contain /login?sso_token=", location)
	}

	// Verify access token is valid.
	parsed, parseErr := url.Parse(location)
	if parseErr != nil {
		t.Fatalf("parse location URL: %v", parseErr)
	}
	accessToken := parsed.Query().Get("sso_token")
	claims, claimsErr := auth.ValidateToken(testJWTSecret, accessToken)
	if claimsErr != nil {
		t.Fatalf("access token validation failed: %v", claimsErr)
	}
	if claims.UserID != "user-uuid-sso" {
		t.Errorf("claims.UserID = %q, want %q", claims.UserID, "user-uuid-sso")
	}

	// Verify refresh token cookie was set.
	var refreshCookie *http.Cookie
	var stateCleared, orgCleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "refresh_token" && c.Value != "" {
			refreshCookie = c
		}
		if c.Name == "sso_state" && c.MaxAge < 0 {
			stateCleared = true
		}
		if c.Name == "sso_org" && c.MaxAge < 0 {
			orgCleared = true
		}
	}
	if refreshCookie == nil {
		t.Fatal("refresh_token cookie not set")
	}
	if !stateCleared {
		t.Error("sso_state cookie was not cleared")
	}
	if !orgCleared {
		t.Error("sso_org cookie was not cleared")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUnlinkIdentity_AllowedWithPassword(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT password FROM users WHERE id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"password"}).AddRow("$2a$10$hashed"))

	mock.ExpectQuery(`SELECT count\(\*\) FROM external_identities WHERE user_id = \$1`).
		WithArgs("user-1").
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(1))

	mock.ExpectExec(`DELETE FROM external_identities WHERE user_id = \$1 AND provider = \$2`).
		WithArgs("user-1", "google").
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	req := httptest.NewRequest(http.MethodDelete, "/api/sso/identities/google", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)
	rec := callWithChiParam(handler.UnlinkIdentity, http.MethodDelete, "/api/sso/identities/{provider}", "provider", "google", req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// --- SCIM Token Management Tests ---

func TestGenerateSCIMToken(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("admin", "business"))

	mock.ExpectExec(`INSERT INTO organization_scim_tokens`).
		WithArgs("org-1", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	req := httptest.NewRequest(http.MethodPost, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.GenerateSCIMToken, http.MethodPost, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["token"] == "" {
		t.Error("expected token in response")
	}
	if !strings.HasPrefix(resp["token"], "scim_") {
		t.Errorf("token %q should start with scim_", resp["token"])
	}
}

func TestGenerateSCIMToken_Forbidden(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("member", "business"))

	req := httptest.NewRequest(http.MethodPost, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.GenerateSCIMToken, http.MethodPost, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("got status %d, want 403", rec.Code)
	}
}

func TestRevokeSCIMToken(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("owner", "business"))

	mock.ExpectExec(`DELETE FROM organization_scim_tokens WHERE organization_id = \$1`).
		WithArgs("org-1").
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	req := httptest.NewRequest(http.MethodDelete, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.RevokeSCIMToken, http.MethodDelete, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200", rec.Code)
	}
}

func TestGetSCIMToken_Configured(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("admin", "business"))

	mock.ExpectQuery(`SELECT created_at FROM organization_scim_tokens WHERE organization_id = \$1`).
		WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"created_at"}).AddRow(time.Now()))

	req := httptest.NewRequest(http.MethodGet, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.GetSCIMToken, http.MethodGet, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200", rec.Code)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["configured"] != true {
		t.Error("expected configured to be true")
	}
}

func TestGenerateSCIMToken_RequiresBusinessPlan(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("admin", "pro"))
	mock.ExpectQuery(`SELECT EXISTS`).WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(false))

	req := httptest.NewRequest(http.MethodPost, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.GenerateSCIMToken, http.MethodPost, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("got status %d, want 403", rec.Code)
	}
}

// A personal Business subscription covers the workspaces its holder owns.
func TestGenerateSCIMToken_OwnerBusinessCoversWorkspace(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("owner", "free"))
	mock.ExpectQuery(`SELECT EXISTS`).WithArgs("org-1").
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec(`INSERT INTO organization_scim_tokens`).
		WithArgs("org-1", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	req := httptest.NewRequest(http.MethodPost, "/api/organizations/org-1/scim-token", nil)
	req = req.WithContext(auth.ContextWithUserID(req.Context(), "user-1"))

	rec := callWithChiParam(handler.GenerateSCIMToken, http.MethodPost, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusOK {
		t.Errorf("got status %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
}

func TestGetSCIMToken_QueryErrorReturns500(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	mock.ExpectQuery(`SELECT om\.role, o\.subscription_plan FROM organization_members om JOIN organizations o ON o\.id = om\.organization_id`).
		WithArgs("org-1", "user-1").
		WillReturnRows(pgxmock.NewRows([]string{"role", "subscription_plan"}).AddRow("admin", "business"))

	mock.ExpectQuery(`SELECT created_at FROM organization_scim_tokens WHERE organization_id = \$1`).
		WithArgs("org-1").
		WillReturnError(pgx.ErrTxClosed)

	req := httptest.NewRequest(http.MethodGet, "/api/organizations/org-1/scim-token", nil)
	ctx := auth.ContextWithUserID(req.Context(), "user-1")
	req = req.WithContext(ctx)

	rec := callWithChiParam(handler.GetSCIMToken, http.MethodGet, "/", "orgId", "org-1", req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("got status %d, want 500; body: %s", rec.Code, rec.Body.String())
	}
}

// With registration off, an install is invite-only: social sign-in must not
// open a back door by creating accounts for anyone with a GitHub or
// Microsoft account. Existing users still sign in, and invited people can
// still join this way.
func expectUnknownSocialUser(t *testing.T, handler *Handler, mock pgxmock.PgxPoolIface) {
	t.Helper()
	handler.RegisterProvider("github", &mockProvider{
		authURL:  "https://github.com/login",
		userInfo: &UserInfo{ExternalID: "gh-777", Email: "stranger@example.com", Name: "Stranger"},
	})
	mock.ExpectQuery(`SELECT user_id FROM external_identities`).
		WithArgs("github", "gh-777").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("stranger@example.com").
		WillReturnError(pgx.ErrNoRows)
}

func runSocialCallback(handler *Handler) *httptest.ResponseRecorder {
	state := "valid-state-777"
	req := httptest.NewRequest(http.MethodGet, "/api/sso/github/callback?code=c&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	return callWithChiParam(handler.Callback, http.MethodGet, "/api/sso/{provider}/callback", "provider", "github", req)
}

func TestCallback_RegistrationOff_RefusesNewAccount(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()
	handler.SetRegistrationEnabled(false)
	expectUnknownSocialUser(t, handler, mock)
	mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM organization_invites`).
		WithArgs("stranger@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(false))

	rec := runSocialCallback(handler)

	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "sso_error=") || !strings.Contains(loc, "registration") {
		t.Fatalf("want a registration-closed error, got %d %q", rec.Code, loc)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unexpected database work (an account may have been created): %v", err)
	}
}

func TestCallback_RegistrationOff_InvitedPersonCanJoin(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()
	handler.SetRegistrationEnabled(false)
	expectUnknownSocialUser(t, handler, mock)
	mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM organization_invites`).
		WithArgs("stranger@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`INSERT INTO users`).
		WithArgs("stranger@example.com", "", "Stranger").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("user-777"))
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-777", "github", "gh-777", "stranger@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-777", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	rec := runSocialCallback(handler)

	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "sso_token=") {
		t.Fatalf("want the invited person signed in, got %d %q", rec.Code, loc)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestProviders_IncludesDisplayNames(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("google", &mockProvider{})
	handler.RegisterProvider("oidc", &mockProvider{})
	handler.SetDisplayName("oidc", "Authentik")

	req := httptest.NewRequest(http.MethodGet, "/api/sso/providers", nil)
	rec := httptest.NewRecorder()
	handler.Providers(rec, req)

	var resp providersResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := resp.DisplayNames["oidc"]; got != "Authentik" {
		t.Errorf("displayNames[oidc] = %q, want Authentik", got)
	}
	if _, ok := resp.DisplayNames["google"]; ok {
		t.Errorf("displayNames = %v, want no entry for google", resp.DisplayNames)
	}
}

func TestCallback_DefaultWorkspace_NewUserJoinsAsMember(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("oidc", &mockProvider{
		userInfo: &UserInfo{ExternalID: "idp-1", Email: "new@example.com", Name: "New"},
	})
	handler.SetDefaultWorkspace("oidc", "org-team")

	mock.ExpectQuery(`SELECT user_id FROM external_identities`).
		WithArgs("oidc", "idp-1").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("new@example.com").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`INSERT INTO users`).
		WithArgs("new@example.com", "", "New").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("user-new"))
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-new", "oidc", "idp-1", "new@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`INSERT INTO organization_members \(organization_id, user_id, role\) VALUES \(\$1, \$2, 'member'\) ON CONFLICT DO NOTHING`).
		WithArgs("org-team", "user-new").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-new", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "state-default-ws"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/oidc/callback?code=c&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	rec := callWithChiParam(handler.Callback, http.MethodGet, "/api/auth/sso/{provider}/callback", "provider", "oidc", req)

	if !strings.Contains(rec.Header().Get("Location"), "/login?sso_token=") {
		t.Fatalf("Location = %q, want /login?sso_token=", rec.Header().Get("Location"))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCallback_DefaultWorkspace_FirstLinkJoinsAsMember(t *testing.T) {
	handler, mock := newTestHandler(t)
	defer mock.Close()

	handler.RegisterProvider("oidc", &mockProvider{
		userInfo: &UserInfo{ExternalID: "idp-2", Email: "existing@example.com", Name: "Existing"},
	})
	handler.SetDefaultWorkspace("oidc", "org-team")

	mock.ExpectQuery(`SELECT user_id FROM external_identities`).
		WithArgs("oidc", "idp-2").
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT id, email_verified FROM users WHERE email = \$1`).
		WithArgs("existing@example.com").
		WillReturnRows(pgxmock.NewRows([]string{"id", "email_verified"}).AddRow("user-existing", true))
	mock.ExpectExec(`INSERT INTO external_identities`).
		WithArgs("user-existing", "oidc", "idp-2", "existing@example.com").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`INSERT INTO organization_members`).
		WithArgs("org-team", "user-existing").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`INSERT INTO refresh_tokens`).
		WithArgs(pgxmock.AnyArg(), "user-existing", pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	state := "state-default-ws-link"
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/oidc/callback?code=c&state="+state, nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: state})
	callWithChiParam(handler.Callback, http.MethodGet, "/api/auth/sso/{provider}/callback", "provider", "oidc", req)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
