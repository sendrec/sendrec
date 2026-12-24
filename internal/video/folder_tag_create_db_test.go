package video

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

func createFolderOrTag(t *testing.T, create http.HandlerFunc, user, org, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	ctx := auth.ContextWithUserID(req.Context(), user)
	if org != "" {
		ctx = auth.ContextWithOrg(ctx, org, "member")
	}
	rec := httptest.NewRecorder()
	create(rec, req.WithContext(ctx))
	if rec.Code != want {
		t.Fatalf("want %d, got %d: %s", want, rec.Code, rec.Body)
	}
	return rec
}

func TestFolderAndTagNamesDB_PerCreatorAndLibrary(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	member := seedMember(t, pool, org, "member@example.com", "member")
	other := mustID(t, pool, `INSERT INTO organizations (name, slug) VALUES ('Other', 'other') RETURNING id`)
	mustExec(t, pool, `INSERT INTO organization_members (organization_id, user_id, role) VALUES ($1, $2, 'owner')`, other, user)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	for _, tc := range []struct {
		name   string
		create http.HandlerFunc
	}{
		{"folders", h.CreateFolder},
		{"tags", h.CreateTag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const body = `{"name":"Notes"}`
			createFolderOrTag(t, tc.create, user, org, body, http.StatusCreated)
			createFolderOrTag(t, tc.create, user, org, body, http.StatusConflict)
			createFolderOrTag(t, tc.create, user, "", body, http.StatusCreated)
			createFolderOrTag(t, tc.create, user, "", body, http.StatusConflict)
			createFolderOrTag(t, tc.create, user, other, body, http.StatusCreated)
			createFolderOrTag(t, tc.create, member, org, body, http.StatusCreated)
		})
	}
}

func TestPersonalFolderAndTagLimitsDB(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	mustExec(t, pool, `INSERT INTO folders (user_id, organization_id, name, position) VALUES ($1, $2, 'Team', 500)`, user, org)
	mustExec(t, pool, `INSERT INTO tags (user_id, organization_id, name) VALUES ($1, $2, 'Team')`, user, org)
	mustExec(t, pool, `INSERT INTO folders (user_id, name, position)
		SELECT $1, 'Home ' || i, i FROM generate_series(1, $2::int) i`, user, maxFoldersPerUser-1)
	mustExec(t, pool, `INSERT INTO tags (user_id, name)
		SELECT $1, 'Home ' || i FROM generate_series(1, $2::int) i`, user, maxTagsPerUser-1)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	rec := createFolderOrTag(t, h.CreateFolder, user, "", `{"name":"Last"}`, http.StatusCreated)
	var folder folderItem
	if err := json.Unmarshal(rec.Body.Bytes(), &folder); err != nil {
		t.Fatal(err)
	}
	if folder.Position != maxFoldersPerUser {
		t.Errorf("position = %d, want %d", folder.Position, maxFoldersPerUser)
	}
	createFolderOrTag(t, h.CreateFolder, user, "", `{"name":"Overflow"}`, http.StatusForbidden)
	createFolderOrTag(t, h.CreateTag, user, "", `{"name":"Last"}`, http.StatusCreated)
	createFolderOrTag(t, h.CreateTag, user, "", `{"name":"Overflow"}`, http.StatusForbidden)
}
