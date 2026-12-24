package video

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
)

func TestPersonalFolderAndTagListsDB(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	folder := mustID(t, pool, `INSERT INTO folders (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	tag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	mustExec(t, pool, `INSERT INTO folders (user_id, organization_id, name) VALUES ($1, $2, 'Team')`, user, org)
	mustExec(t, pool, `INSERT INTO tags (user_id, organization_id, name) VALUES ($1, $2, 'Team')`, user, org)

	// Older edits could leave a workspace video linked to personal metadata.
	personal := seedVideo(t, pool, user, nil, "personal")
	workspace := seedVideo(t, pool, user, &org, "workspace")
	mustExec(t, pool, `UPDATE videos SET folder_id = $1 WHERE id IN ($2, $3)`, folder, personal, workspace)
	mustExec(t, pool, `INSERT INTO video_tags (video_id, tag_id) VALUES ($1, $3), ($2, $3)`, personal, workspace, tag)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	var folders []folderItem
	getJSONAs(t, user, "/api/folders", "/api/folders", h.ListFolders, &folders)
	if len(folders) != 1 || folders[0].ID != folder || folders[0].VideoCount != 1 {
		t.Errorf("want only the personal folder with one video, got %+v", folders)
	}
	var tags []tagItem
	getJSONAs(t, user, "/api/tags", "/api/tags", h.ListTags, &tags)
	if len(tags) != 1 || tags[0].ID != tag || tags[0].VideoCount != 1 {
		t.Errorf("want only the personal tag with one video, got %+v", tags)
	}
}

func TestPersonalVideoTagsDB_LegacyWorkspaceTagDoesNotBlockEdits(t *testing.T) {
	pool := accountDB(t)
	user, org := seedUserAndOrg(t, pool)
	video := seedVideo(t, pool, user, nil, "personal")
	home := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	team := mustID(t, pool, `INSERT INTO tags (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	mustExec(t, pool, `INSERT INTO video_tags (video_id, tag_id) VALUES ($1, $2), ($1, $3)`, video, home, team)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	var items []listItem
	getJSONAs(t, user, "/api/videos", "/api/videos?tag_id="+home, h.List, &items)
	if len(items) != 1 || len(items[0].Tags) != 1 || items[0].Tags[0].ID != home {
		t.Errorf("want only the personal tag in the list, got %+v", items)
	}
	getJSONAs(t, user, "/api/videos", "/api/videos?tag_id="+team, h.List, &items)
	if len(items) != 0 {
		t.Error("workspace tag matched a personal video")
	}

	var detail listItem
	getJSONAs(t, user, "/api/videos/{id}", "/api/videos/"+video, h.Get, &detail)
	if len(detail.Tags) != 1 || detail.Tags[0].ID != home {
		t.Errorf("want only the personal tag in video detail, got %+v", detail.Tags)
	}

	// Video Detail sends all remaining IDs when the user toggles off Home.
	remaining := []string{}
	for _, tag := range detail.Tags {
		if tag.ID != home {
			remaining = append(remaining, tag.ID)
		}
	}
	body, err := json.Marshal(setVideoTagsRequest{TagIDs: remaining})
	if err != nil {
		t.Fatal(err)
	}
	req := withURLParam(httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body)), "id", video)
	rec := httptest.NewRecorder()
	h.SetVideoTags(rec, req.WithContext(auth.ContextWithUserID(req.Context(), user)))
	if rec.Code != http.StatusNoContent || exists(t, pool, `SELECT 1 FROM video_tags WHERE video_id = $1`, video) {
		t.Errorf("clearing personal tags failed: %d %s", rec.Code, rec.Body)
	}
}

func TestPersonalFolderAndTagEditsDB(t *testing.T) {
	pool := accountDB(t)
	_, org := seedUserAndOrg(t, pool)
	user := seedMember(t, pool, org, "member@example.com", "member")
	personal := seedVideo(t, pool, user, nil, "personal")
	workspace := seedVideo(t, pool, user, &org, "workspace")
	homeFolder := mustID(t, pool, `INSERT INTO folders (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	homeTag := mustID(t, pool, `INSERT INTO tags (user_id, name) VALUES ($1, 'Home') RETURNING id`, user)
	folder := mustID(t, pool, `INSERT INTO folders (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	tag := mustID(t, pool, `INSERT INTO tags (user_id, organization_id, name) VALUES ($1, $2, 'Team') RETURNING id`, user, org)
	mustExec(t, pool, `UPDATE videos SET folder_id = $1 WHERE id = $2`, folder, workspace)
	mustExec(t, pool, `INSERT INTO video_tags (video_id, tag_id) VALUES ($1, $2)`, workspace, tag)
	mustExec(t, pool, `DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org, user)

	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testHMACSecret, false)
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		id      string
		body    string
		want    int
	}{
		{"assign personal folder", h.SetVideoFolder, personal, `{"folderId":"` + homeFolder + `"}`, http.StatusNoContent},
		{"assign personal tag", h.SetVideoTags, personal, `{"tagIds":["` + homeTag + `"]}`, http.StatusNoContent},
		{"clear workspace folder", h.SetVideoFolder, workspace, `{"folderId":null}`, http.StatusNotFound},
		{"clear workspace tags", h.SetVideoTags, workspace, `{"tagIds":[]}`, http.StatusNotFound},
		{"assign workspace folder", h.SetVideoFolder, personal, `{"folderId":"` + folder + `"}`, http.StatusNotFound},
		{"assign workspace tag", h.SetVideoTags, personal, `{"tagIds":["` + tag + `"]}`, http.StatusBadRequest},
		{"rename workspace folder", h.UpdateFolder, folder, `{"name":"Changed"}`, http.StatusNotFound},
		{"rename workspace tag", h.UpdateTag, tag, `{"name":"Changed"}`, http.StatusNotFound},
		{"delete workspace folder", h.DeleteFolder, folder, "", http.StatusNotFound},
		{"delete workspace tag", h.DeleteTag, tag, "", http.StatusNotFound},
	} {
		method := http.MethodPut
		if tc.body == "" {
			method = http.MethodDelete
		}
		req := withURLParam(httptest.NewRequest(method, "/", strings.NewReader(tc.body)), "id", tc.id)
		rec := httptest.NewRecorder()
		tc.handler(rec, req.WithContext(auth.ContextWithUserID(req.Context(), user)))
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d: %s", tc.name, rec.Code, tc.want, rec.Body)
		}
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND folder_id = $2`, personal, homeFolder) {
		t.Error("personal folder assignment missing")
	}
	if !exists(t, pool, `SELECT 1 FROM video_tags WHERE video_id = $1 AND tag_id = $2`, personal, homeTag) {
		t.Error("personal tag assignment missing")
	}
	if !exists(t, pool, `SELECT 1 FROM videos WHERE id = $1 AND folder_id = $2`, workspace, folder) {
		t.Error("workspace folder changed")
	}
	if !exists(t, pool, `SELECT 1 FROM video_tags WHERE video_id = $1 AND tag_id = $2`, workspace, tag) {
		t.Error("workspace tags changed")
	}
}
