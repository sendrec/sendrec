package scim

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sendrec/sendrec/internal/database"
)

type scimFixture struct {
	router http.Handler
	pool   *pgxpool.Pool
	orgID  string
}

func newSCIMFixture(t *testing.T) *scimFixture {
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

	f := &scimFixture{pool: db.Pool}
	f.exec(t, "DELETE FROM notification_preferences WHERE user_id IN (SELECT id FROM users WHERE email LIKE '%@scim-test.example')")
	f.exec(t, "DELETE FROM users WHERE email LIKE '%@scim-test.example'")
	f.exec(t, "DELETE FROM organizations WHERE slug = 'scim-test'")
	f.orgID = f.id(t, "INSERT INTO organizations (name, slug) VALUES ('Acme', 'scim-test') RETURNING id")

	h := NewHandler(db.Pool, "http://localhost:8080")
	r := chi.NewRouter()
	r.Route("/{orgId}/Users", func(r chi.Router) {
		r.Get("/", h.ListUsers)
		r.Post("/", h.CreateUser)
		r.Get("/{id}", h.GetUser)
		r.Put("/{id}", h.ReplaceUser)
		r.Patch("/{id}", h.PatchUser)
	})
	f.router = r
	return f
}

func (f *scimFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f *scimFixture) id(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (f *scimFixture) do(t *testing.T, method, path, body string, wantStatus int, out any) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(method, "/"+f.orgID+"/Users"+path, strings.NewReader(body)))
	if rec.Code != wantStatus {
		t.Fatalf("%s %s: status = %d, want %d; body = %s", method, path, rec.Code, wantStatus, rec.Body)
	}
	if out != nil {
		if err := json.NewDecoder(rec.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *scimFixture) existingUser(t *testing.T) string {
	t.Helper()
	return f.id(t, "INSERT INTO users (email, password, name, email_verified) VALUES ('owner@scim-test.example', 'hash', 'Owner', true) RETURNING id")
}

func (f *scimFixture) expectProfile(t *testing.T, userID, email, name string) {
	t.Helper()
	var gotEmail, gotName string
	if err := f.pool.QueryRow(context.Background(), "SELECT email, name FROM users WHERE id = $1", userID).Scan(&gotEmail, &gotName); err != nil {
		t.Fatal(err)
	}
	if gotEmail != email || gotName != name {
		t.Fatalf("profile = %q %q, want %q %q", gotEmail, gotName, email, name)
	}
}

func (f *scimFixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSCIMDB_ProvisionedUserLifecycle(t *testing.T) {
	f := newSCIMFixture(t)

	var user SCIMUser
	f.do(t, http.MethodPost, "", `{"userName":"new@scim-test.example","name":{"formatted":"New"},"externalId":"ext-1"}`, http.StatusCreated, &user)
	if user.ExternalID != "ext-1" || !user.Active {
		t.Fatalf("created = %+v", user)
	}

	// Signing in adds the identity provider's own subject, which is not the
	// externalId the directory knows this person by.
	f.exec(t, "INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, $2, 'sso-subject', 'new@scim-test.example')", user.ID, f.orgID)
	f.do(t, http.MethodGet, "/"+user.ID, "", http.StatusOK, &user)
	if user.ExternalID != "ext-1" {
		t.Fatalf("externalId after sign-in = %q, want ext-1", user.ExternalID)
	}

	f.do(t, http.MethodPut, "/"+user.ID,
		`{"userName":"renamed@scim-test.example","name":{"formatted":"Renamed"},"externalId":"ext-2","active":true}`, http.StatusOK, &user)
	f.expectProfile(t, user.ID, "renamed@scim-test.example", "Renamed")
	if user.ExternalID != "ext-2" {
		t.Fatalf("externalId after update = %q, want ext-2", user.ExternalID)
	}

	var list SCIMListResponse
	f.do(t, http.MethodGet, "", "", http.StatusOK, &list)
	if list.TotalResults != 1 || len(list.Resources) != 1 {
		t.Fatalf("list = %+v, want the user once", list)
	}
	f.do(t, http.MethodGet, `?filter=userName+eq+%22renamed@scim-test.example%22`, "", http.StatusOK, &list)
	if list.TotalResults != 1 || len(list.Resources) != 1 {
		t.Fatalf("filtered list = %+v, want the user once", list)
	}

	f.do(t, http.MethodPatch, "/"+user.ID, `{"Operations":[{"op":"replace","path":"active","value":false}]}`, http.StatusNoContent, nil)
	f.do(t, http.MethodGet, "/"+user.ID, "", http.StatusOK, &user)
	if user.Active {
		t.Fatal("still active after deactivation")
	}
	f.do(t, http.MethodPatch, "/"+user.ID, `{"Operations":[{"op":"replace","path":"active","value":true}]}`, http.StatusOK, &user)
	if !user.Active {
		t.Fatal("not active after reactivation")
	}
}

func TestSCIMDB_UpdatesAreScopedToTheWorkspace(t *testing.T) {
	f := newSCIMFixture(t)
	userID := f.existingUser(t)

	f.do(t, http.MethodPut, "/"+userID, `{"userName":"changed@scim-test.example","name":{"formatted":"Changed"},"externalId":"x","active":true}`, http.StatusNotFound, nil)
	f.do(t, http.MethodPatch, "/"+userID, `{"Operations":[{"op":"replace","path":"userName","value":"changed@scim-test.example"}]}`, http.StatusNotFound, nil)
	f.do(t, http.MethodPatch, "/"+userID, `{"Operations":[{"op":"replace","path":"active","value":true}]}`, http.StatusNotFound, nil)

	f.expectProfile(t, userID, "owner@scim-test.example", "Owner")
	if n := f.count(t, "SELECT count(*) FROM organization_members WHERE user_id = $1", userID); n != 0 {
		t.Fatalf("memberships = %d, want 0", n)
	}
	if n := f.count(t, "SELECT count(*) FROM external_identities WHERE user_id = $1", userID); n != 0 {
		t.Fatalf("identities = %d, want 0", n)
	}
}

func TestSCIMDB_ExistingAccountKeepsItsProfileAndSignIn(t *testing.T) {
	f := newSCIMFixture(t)
	userID := f.existingUser(t)

	var user SCIMUser
	f.do(t, http.MethodPost, "", `{"userName":"owner@scim-test.example","externalId":"ext-1"}`, http.StatusOK, &user)
	if user.ID != userID || user.ExternalID != "ext-1" || !user.Active {
		t.Fatalf("provisioned = %+v", user)
	}
	// A retry finds the same person.
	f.do(t, http.MethodPost, "", `{"userName":"owner@scim-test.example","externalId":"ext-1"}`, http.StatusOK, nil)

	f.do(t, http.MethodPut, "/"+userID, `{"userName":"changed@scim-test.example","name":{"formatted":"Changed"},"externalId":"ext-2","active":true}`, http.StatusOK, &user)
	if user.UserName != "owner@scim-test.example" {
		t.Fatalf("userName = %q, want the account's own", user.UserName)
	}
	f.expectProfile(t, userID, "owner@scim-test.example", "Owner")

	if n := f.count(t, "SELECT count(*) FROM external_identities WHERE user_id = $1 AND provider = $2", userID, f.orgID); n != 0 {
		t.Fatalf("sign-in identities = %d, want 0", n)
	}
}
