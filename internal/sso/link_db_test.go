package sso

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/database"
	"github.com/sendrec/sendrec/internal/integration"
)

const linkTestPassword = "correct-password"

type linkFixture struct {
	handler *Handler
	pool    *pgxpool.Pool
	orgID   string
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := database.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(dbURL); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	allowPrivateIssuers(t)
	idp, _ := newOIDCTestServer(t)
	t.Cleanup(idp.Close)

	f := &linkFixture{
		handler: NewHandler(db.Pool, testJWTSecret, testBaseURL, false, testEncryptionKey),
		pool:    db.Pool,
	}
	// The test identity provider always signs in as this address.
	f.exec(t, "DELETE FROM notification_preferences WHERE user_id IN (SELECT id FROM users WHERE email = 'oidc@example.com')")
	f.exec(t, "DELETE FROM users WHERE email = 'oidc@example.com'")
	f.exec(t, "DELETE FROM organizations WHERE slug = 'sso-link-test'")
	f.orgID = f.id(t, "INSERT INTO organizations (name, slug) VALUES ('Acme', 'sso-link-test') RETURNING id")

	secret, err := integration.Encrypt(testEncryptionKey, "test-client-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	f.exec(t, `INSERT INTO organization_sso_configs (organization_id, provider, issuer_url, client_id, client_secret_encrypted)
		VALUES ($1, 'oidc', $2, 'test-client-id', $3)`, f.orgID, idp.URL, secret)
	return f
}

func (f *linkFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f *linkFixture) id(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (f *linkFixture) user(t *testing.T, password string) string {
	t.Helper()
	hash := ""
	if password != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		hash = string(b)
	}
	return f.id(t, "INSERT INTO users (email, password, name, email_verified) VALUES ('oidc@example.com', $1, 'Owner', true) RETURNING id", hash)
}

// access reports whether the workspace's identity provider is linked to the
// user, and whether the user is a member.
func (f *linkFixture) access(t *testing.T, userID string) (linked, member bool) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM external_identities WHERE user_id = $1 AND provider = $2::text AND external_id = 'oidc-user-123'),
		        EXISTS (SELECT 1 FROM organization_members WHERE user_id = $1 AND organization_id = $2::uuid)`,
		userID, f.orgID,
	).Scan(&linked, &member); err != nil {
		t.Fatal(err)
	}
	return linked, member
}

func (f *linkFixture) signIn(t *testing.T) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/org/callback?code=c&state=s", nil)
	req.AddCookie(&http.Cookie{Name: "sso_state", Value: "s"})
	req.AddCookie(&http.Cookie{Name: "sso_org", Value: f.orgID})
	rec := httptest.NewRecorder()
	f.handler.OrgCallback(rec, req)
	return rec.Result()
}

func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name && c.Value != "" {
			return c
		}
	}
	return nil
}

func (f *linkFixture) confirm(cookie *http.Cookie, password string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/sso/link", strings.NewReader(string(body)))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.handler.ConfirmLink(rec, req)
	return rec
}

func TestOrgSignInDB_ExistingAccountConfirmsWithPasswordOnce(t *testing.T) {
	f := newLinkFixture(t)
	userID := f.user(t, linkTestPassword)

	resp := f.signIn(t)
	if got := resp.Header.Get("Location"); got != testBaseURL+"/login/connect" {
		t.Fatalf("Location = %q, want the confirmation page", got)
	}
	if cookieNamed(resp, "refresh_token") != nil {
		t.Fatal("session issued before confirmation")
	}
	if linked, member := f.access(t, userID); linked || member {
		t.Fatalf("before confirmation: linked = %v, member = %v", linked, member)
	}
	link := cookieNamed(resp, "sso_link")
	if link == nil || !link.HttpOnly || link.SameSite != http.SameSiteStrictMode {
		t.Fatalf("sso_link cookie = %+v", link)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/auth/sso/link", nil)
	req.AddCookie(link)
	rec := httptest.NewRecorder()
	f.handler.PendingLink(rec, req)
	var pending map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&pending); err != nil {
		t.Fatal(err)
	}
	if pending["email"] != "oidc@example.com" || pending["workspace"] != "Acme" {
		t.Fatalf("pending = %v", pending)
	}

	if rec := f.confirm(link, "wrong-password"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: status = %d", rec.Code)
	}
	if linked, member := f.access(t, userID); linked || member {
		t.Fatalf("after wrong password: linked = %v, member = %v", linked, member)
	}

	rec = f.confirm(link, linkTestPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm: status = %d, body = %s", rec.Code, rec.Body)
	}
	var tokens map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&tokens); err != nil {
		t.Fatal(err)
	}
	if claims, err := auth.ValidateToken(testJWTSecret, tokens["accessToken"]); err != nil || claims.UserID != userID {
		t.Fatalf("claims = %+v, err = %v", claims, err)
	}
	if cookieNamed(rec.Result(), "refresh_token") == nil {
		t.Fatal("no refresh token after confirmation")
	}
	if linked, member := f.access(t, userID); !linked || !member {
		t.Fatalf("after confirmation: linked = %v, member = %v", linked, member)
	}

	if got := f.signIn(t).Header.Get("Location"); !strings.Contains(got, "/login?sso_token=") {
		t.Fatalf("second sign-in: Location = %q", got)
	}
}

// Members with an existing account connect it themselves too.
func TestOrgSignInDB_MembershipDoesNotReplaceConfirmation(t *testing.T) {
	f := newLinkFixture(t)
	userID := f.user(t, "")
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, 'google', 'google-id', 'oidc@example.com')", userID)
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, 'scim:' || $2, 'oidc-user-123', 'oidc@example.com')", userID, f.orgID)
	f.exec(t, "INSERT INTO organization_members (organization_id, user_id, role) VALUES ($1, $2, 'member')", f.orgID, userID)

	resp := f.signIn(t)
	if got := resp.Header.Get("Location"); got != testBaseURL+"/login/connect" {
		t.Fatalf("Location = %q, want the confirmation page", got)
	}
	if rec := f.confirm(cookieNamed(resp, "sso_link"), ""); rec.Code == http.StatusOK {
		t.Fatal("account without a password confirmed with an empty one")
	}
	if linked, _ := f.access(t, userID); linked {
		t.Fatal("linked without confirmation")
	}
}

// A provisioned person has no password to confirm with, and their externalId
// often differs from the subject the identity provider signs in with.
func TestOrgSignInDB_ProvisionedAccountSignsInDirectly(t *testing.T) {
	f := newLinkFixture(t)
	userID := f.user(t, "")
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, $2, 'directory-id', 'oidc@example.com')", userID, f.orgID)

	if got := f.signIn(t).Header.Get("Location"); !strings.Contains(got, "/login?sso_token=") {
		t.Fatalf("Location = %q, want a session", got)
	}
	if linked, member := f.access(t, userID); !linked || !member {
		t.Fatalf("linked = %v, member = %v", linked, member)
	}
}

func TestConfirmLinkDB_RejectsOtherTokens(t *testing.T) {
	f := newLinkFixture(t)
	userID := f.user(t, linkTestPassword)
	access, err := auth.GenerateAccessToken(testJWTSecret, userID)
	if err != nil {
		t.Fatal(err)
	}
	for name, cookie := range map[string]*http.Cookie{
		"none":         nil,
		"access token": {Name: "sso_link", Value: access},
	} {
		if rec := f.confirm(cookie, linkTestPassword); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

// A directory record can't sign anyone in, so it must not let the only real
// sign-in method be removed.
func TestUnlinkIdentityDB_DirectoryRecordIsNotASignInMethod(t *testing.T) {
	f := newLinkFixture(t)
	userID := f.user(t, "")
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, 'google', 'google-id', 'oidc@example.com')", userID)
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, 'scim:' || $2, 'directory-id', 'oidc@example.com')", userID, f.orgID)

	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	req = req.WithContext(auth.ContextWithUserID(req.Context(), userID))
	if rec := callWithChiParam(f.handler.UnlinkIdentity, http.MethodDelete, "/", "provider", "google", req); rec.Code != http.StatusBadRequest {
		t.Fatalf("unlink: status = %d, want 400", rec.Code)
	}

	rec := httptest.NewRecorder()
	f.handler.ListIdentities(rec, req)
	if strings.Contains(rec.Body.String(), "directory-id") {
		t.Fatalf("directory record listed as a connected account: %s", rec.Body)
	}
}
