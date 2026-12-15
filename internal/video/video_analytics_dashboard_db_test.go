package video

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sendrec/sendrec/internal/auth"
)

func TestAnalyticsDashboardDB_TotalVideosSkipsDeleted(t *testing.T) {
	pool := brandingTestDB(t)
	userID, _ := seedUserAndOrg(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM videos WHERE user_id = $1`, userID); err != nil {
		t.Fatalf("reset videos: %v", err)
	}
	for i, status := range []string{"ready", "deleted"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO videos (user_id, title, file_key, share_token, status)
			 VALUES ($1, 'v', $2, $2, $3)`,
			userID, t.Name()+string(rune('a'+i)), status,
		); err != nil {
			t.Fatalf("insert video: %v", err)
		}
	}

	h := NewHandler(pool, &mockStorage{}, "https://app.sendrec.eu", 0, 0, 0, 0, "secret", false)
	req := httptest.NewRequest(http.MethodGet, "/api/analytics/dashboard?range=7d", nil)
	req = req.WithContext(auth.ContextWithUserID(req.Context(), userID))
	rec := httptest.NewRecorder()
	h.AnalyticsDashboard(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp dashboardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Summary.TotalVideos != 1 {
		t.Errorf("totalVideos = %d, want 1 (deleted videos excluded)", resp.Summary.TotalVideos)
	}
}

// Views and milestones both hang off the video, so joining both multiplied
// every view by the number of milestones reached.
func TestAnalyticsDB_MilestonesDoNotMultiplyViews(t *testing.T) {
	pool := accountDB(t)
	name := uniqueName(t)
	owner := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Owner') RETURNING id`, name+"@example.com")
	video := seedVideo(t, pool, owner, nil, name)
	mustExec(t, pool, `UPDATE videos SET email_gate_enabled = true WHERE id = $1`, video)
	mustExec(t, pool, `INSERT INTO video_viewers (video_id, email, viewer_hash) VALUES ($1, 'a@example.com', 'a'), ($1, 'b@example.com', 'b')`, video)
	mustExec(t, pool, `INSERT INTO video_views (video_id, viewer_hash, country, city) VALUES ($1, 'a', 'RO', 'Cluj'), ($1, 'a', 'RO', 'Cluj'), ($1, 'a', 'RO', 'Cluj')`, video)
	mustExec(t, pool, `INSERT INTO view_milestones (video_id, viewer_hash, milestone) VALUES ($1, 'a', 25), ($1, 'a', 50), ($1, 'a', 75), ($1, 'c', 100)`, video)
	h := NewHandler(pool, &mockStorage{}, "https://app.sendrec.eu", 0, 0, 0, 0, "secret", false)

	var dash dashboardResponse
	getJSONAs(t, owner, "/api/analytics/dashboard", "/api/analytics/dashboard", h.AnalyticsDashboard, &dash)
	if len(dash.TopVideos) != 1 {
		t.Fatalf("top videos = %+v, want one", dash.TopVideos)
	}
	if top := dash.TopVideos[0]; top.Views != 3 || top.UniqueViews != 1 || top.Completion != 100 {
		t.Errorf("top video = %d views, %d unique, %d%% watched; want 3, 1, 100%%", top.Views, top.UniqueViews, top.Completion)
	}

	var one analyticsResponse
	getJSONAs(t, owner, "/api/videos/{id}/analytics", "/api/videos/"+video+"/analytics", h.Analytics, &one)
	got := map[string]viewerInfo{}
	for _, v := range one.Viewers {
		got[v.Email] = v
	}
	if a := got["a@example.com"]; a.ViewCount != 3 || a.Completion != 75 || a.Country != "RO" || a.City != "Cluj" {
		t.Errorf("viewer a = %+v, want 3 views, 75%%, Cluj RO", a)
	}
	if b, ok := got["b@example.com"]; !ok || b.ViewCount != 0 || b.Completion != 0 {
		t.Errorf("viewer b = %+v (listed %v), want listed with no views", b, ok)
	}
}

func getJSONAs(t *testing.T, userID, pattern, path string, handle http.HandlerFunc, into any) {
	t.Helper()
	r := chi.NewRouter()
	r.Get(pattern, handle)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req.WithContext(auth.ContextWithUserID(req.Context(), userID)))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		t.Fatal(err)
	}
}
