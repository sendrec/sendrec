package video

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pashagolub/pgxmock/v6"
	"github.com/sendrec/sendrec/internal/auth"
)

type fakeCodeSender struct {
	mu         sync.Mutex
	hasBackend bool
	err        error
	sent       []sentCode
}

type sentCode struct{ to, code string }

func (f *fakeCodeSender) HasBackend() bool { return f.hasBackend }

func (f *fakeCodeSender) SendViewerCode(_ context.Context, to, code string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, sentCode{to, code})
	return nil
}

func (f *fakeCodeSender) last() (sentCode, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return sentCode{}, 0
	}
	return f.sent[len(f.sent)-1], len(f.sent)
}

func serveViewerVerification(t *testing.T, h *Handler, method, orgRole string, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.With(newAuthMiddleware()).Get("/api/settings/viewer-verification", h.GetViewerVerification)
	r.With(newAuthMiddleware()).Put("/api/settings/viewer-verification", h.PutViewerVerification)
	var b []byte
	if body != "" {
		b = []byte(body)
	}
	req := authenticatedRequest(t, method, "/api/settings/viewer-verification", b)
	if orgRole != "" {
		req = req.WithContext(auth.ContextWithOrg(req.Context(), testOrgID, orgRole))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func newVerificationHandler(t *testing.T, sender *fakeCodeSender, billing bool) (*Handler, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mock.Close)
	h := NewHandler(mock, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testJWTSecret, false)
	if sender != nil {
		h.SetViewerCodeSender(sender)
	}
	h.SetBillingEnabled(billing)
	return h, mock
}

func TestGetViewerVerification_Personal(t *testing.T) {
	h, mock := newVerificationHandler(t, &fakeCodeSender{hasBackend: true}, true)
	mock.ExpectQuery(`SELECT verify_viewer_emails, subscription_plan FROM users WHERE id = \$1`).
		WithArgs(testUserID).
		WillReturnRows(pgxmock.NewRows([]string{"verify_viewer_emails", "subscription_plan"}).AddRow(true, "pro"))

	rec := serveViewerVerification(t, h, http.MethodGet, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp viewerVerificationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Enabled || !resp.Available || resp.Unavailable != "" {
		t.Errorf("unexpected response %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestGetViewerVerification_ReportsWhyItIsUnavailable(t *testing.T) {
	cases := []struct {
		name    string
		sender  *fakeCodeSender
		billing bool
		plan    string
		want    string
	}{
		{"free plan on hosted", &fakeCodeSender{hasBackend: true}, true, "free", "plan"},
		{"free plan self-hosted", &fakeCodeSender{hasBackend: true}, false, "free", ""},
		{"no email backend", &fakeCodeSender{hasBackend: false}, true, "pro", "email"},
		{"no sender", nil, true, "pro", "email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, mock := newVerificationHandler(t, tc.sender, tc.billing)
			mock.ExpectQuery(`SELECT verify_viewer_emails, subscription_plan FROM organizations WHERE id = \$1`).
				WithArgs(testOrgID).
				WillReturnRows(pgxmock.NewRows([]string{"verify_viewer_emails", "subscription_plan"}).AddRow(false, tc.plan))

			rec := serveViewerVerification(t, h, http.MethodGet, "member", "")
			var resp viewerVerificationResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Unavailable != tc.want || resp.Available != (tc.want == "") {
				t.Errorf("expected unavailable=%q, got %+v", tc.want, resp)
			}
		})
	}
}

func TestPutViewerVerification_EnablesForOrgAdmin(t *testing.T) {
	h, mock := newVerificationHandler(t, &fakeCodeSender{hasBackend: true}, true)
	mock.ExpectQuery(`SELECT verify_viewer_emails, subscription_plan FROM organizations WHERE id = \$1`).
		WithArgs(testOrgID).
		WillReturnRows(pgxmock.NewRows([]string{"verify_viewer_emails", "subscription_plan"}).AddRow(false, "business"))
	mock.ExpectExec(`UPDATE organizations SET verify_viewer_emails = \$1 WHERE id = \$2`).
		WithArgs(true, testOrgID).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	rec := serveViewerVerification(t, h, http.MethodPut, "admin", `{"enabled":true}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestPutViewerVerification_OrgMemberForbidden(t *testing.T) {
	h, mock := newVerificationHandler(t, &fakeCodeSender{hasBackend: true}, true)
	rec := serveViewerVerification(t, h, http.MethodPut, "member", `{"enabled":true}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestPutViewerVerification_RefusesEnableWhenUnavailable(t *testing.T) {
	cases := []struct {
		name   string
		sender *fakeCodeSender
		plan   string
		status int
		msg    string
	}{
		{"free plan", &fakeCodeSender{hasBackend: true}, "free", http.StatusForbidden, "Pro"},
		{"no email backend", &fakeCodeSender{hasBackend: false}, "pro", http.StatusConflict, "email delivery"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, mock := newVerificationHandler(t, tc.sender, true)
			mock.ExpectQuery(`SELECT verify_viewer_emails, subscription_plan FROM users WHERE id = \$1`).
				WithArgs(testUserID).
				WillReturnRows(pgxmock.NewRows([]string{"verify_viewer_emails", "subscription_plan"}).AddRow(false, tc.plan))

			rec := serveViewerVerification(t, h, http.MethodPut, "", `{"enabled":true}`)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.msg) {
				t.Fatalf("expected %d mentioning %q, got %d: %s", tc.status, tc.msg, rec.Code, rec.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestPutViewerVerification_DisableAlwaysAllowed(t *testing.T) {
	h, mock := newVerificationHandler(t, nil, true)
	mock.ExpectExec(`UPDATE users SET verify_viewer_emails = \$1 WHERE id = \$2`).
		WithArgs(false, testUserID).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	rec := serveViewerVerification(t, h, http.MethodPut, "", `{"enabled":false}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
