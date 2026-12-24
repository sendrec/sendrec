package video

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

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
	for _, tc := range []struct {
		path   string
		create http.HandlerFunc
	}{
		{"/api/folders", h.CreateFolder},
		{"/api/tags", h.CreateTag},
	} {
		t.Run(tc.path, func(t *testing.T) {
			create := func(body string, want int) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				rec := httptest.NewRecorder()
				tc.create(rec, req.WithContext(auth.ContextWithUserID(req.Context(), user)))
				if rec.Code != want {
					t.Fatalf("want %d, got %d: %s", want, rec.Code, rec.Body)
				}
				return rec
			}
			rec := create(`{"name":"Last"}`, http.StatusCreated)
			if tc.path == "/api/folders" {
				var folder folderItem
				if err := json.Unmarshal(rec.Body.Bytes(), &folder); err != nil {
					t.Fatal(err)
				}
				if folder.Position != maxFoldersPerUser {
					t.Errorf("position = %d, want %d", folder.Position, maxFoldersPerUser)
				}
			}
			create(`{"name":"Overflow"}`, http.StatusForbidden)
		})
	}
}
