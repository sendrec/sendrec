package billing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pashagolub/pgxmock/v6"
)

func TestUpdateCustomerEmail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/v1/customers" {
			t.Errorf("expected PATCH /v1/customers, got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "test-key" {
			t.Errorf("expected x-api-key test-key, got %q", r.Header.Get("x-api-key"))
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["customer_id"] != "cust_1" || body["email"] != "Billing@Acme.com" {
			t.Errorf("unexpected body %v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "cust_1", "email": "billing@acme.com"})
	}))
	defer server.Close()

	got, err := New("test-key", server.URL).UpdateCustomerEmail(context.Background(), "cust_1", "Billing@Acme.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "billing@acme.com" {
		t.Errorf("expected the email Creem stored, got %q", got)
	}
}

func TestUpdateCustomerEmail_Taken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer server.Close()

	_, err := New("test-key", server.URL).UpdateCustomerEmail(context.Background(), "cust_1", "a@acme.com")
	if !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("expected ErrEmailTaken, got %v", err)
	}
}

func TestUpdateCustomerEmail_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := New("test-key", server.URL).UpdateCustomerEmail(context.Background(), "cust_1", "a@acme.com")
	if err == nil || errors.Is(err, ErrEmailTaken) {
		t.Fatalf("expected a plain error, got %v", err)
	}
}

// creemCustomerServer reports owner@acme.com as the current customer email,
// answers PATCH /v1/customers with status, and counts the PATCH calls.
func creemCustomerServer(t *testing.T, status int, calls *int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Path != "/v1/customers" || r.URL.Query().Get("customer_id") != "cust_1" {
				t.Errorf("unexpected customer lookup %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "cust_1", "email": "owner@acme.com"})
			return
		}
		*calls++
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": body["customer_id"], "email": strings.ToLower(body["email"])})
	}))
	t.Cleanup(server.Close)
	return server
}

func putInvoiceEmail(t *testing.T, h *Handlers, org bool, email string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	path := "/api/settings/billing/invoice-email"
	if org {
		router.With(injectUserID("user-123")).Put("/api/organizations/{orgId}/billing/invoice-email", h.UpdateOrgInvoiceEmail)
		path = "/api/organizations/org-123/billing/invoice-email"
	} else {
		router.With(injectUserID("user-123")).Put(path, h.UpdateInvoiceEmail)
	}
	body, _ := json.Marshal(map[string]string{"email": email})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(body))))
	return rec
}

func expectCustomer(mock pgxmock.PgxPoolIface, table, id string, customerID any, owners int) {
	mock.ExpectQuery(`SELECT creem_customer_id FROM ` + table + ` WHERE id = \$1`).
		WithArgs(id).
		WillReturnRows(pgxmock.NewRows([]string{"creem_customer_id"}).AddRow(customerID))
	if customerID == nil || customerID == "" {
		return
	}
	mock.ExpectQuery(`SELECT \(SELECT count\(\*\) FROM users WHERE creem_customer_id = \$1\) \+ \(SELECT count\(\*\) FROM organizations WHERE creem_customer_id = \$1\)`).
		WithArgs(customerID).
		WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(int64(owners)))
}

func expectRole(mock pgxmock.PgxPoolIface, role string) {
	mock.ExpectQuery(`SELECT role FROM organization_members WHERE organization_id = \$1 AND user_id = \$2`).
		WithArgs("org-123", "user-123").
		WillReturnRows(pgxmock.NewRows([]string{"role"}).AddRow(role))
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Error string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error
}

func TestUpdateInvoiceEmail(t *testing.T) {
	cases := []struct {
		name       string
		org        bool
		role       string
		email      string
		customerID any
		owners     int
		creem      int
		wantStatus int
		wantCalls  int
		wantError  string
	}{
		{name: "personal", email: " Billing@Acme.com ", customerID: "cust_1", owners: 1, creem: 200, wantStatus: 200, wantCalls: 1},
		{name: "workspace owner", org: true, role: "owner", email: "billing@acme.com", customerID: "cust_1", owners: 1, creem: 200, wantStatus: 200, wantCalls: 1},
		{name: "workspace admin", org: true, role: "admin", email: "billing@acme.com", wantStatus: 403, wantError: "only org owners can manage billing"},
		{name: "invalid email", email: "billing@acme", wantStatus: 400, wantError: "enter a valid email address"},
		{name: "no subscription yet", email: "billing@acme.com", customerID: nil, wantStatus: 400,
			wantError: "there is no billing account yet: receipts go to the email you enter at checkout"},
		{name: "empty customer id", email: "billing@acme.com", customerID: "", wantStatus: 400,
			wantError: "there is no billing account yet: receipts go to the email you enter at checkout"},
		{name: "creem refuses the address", email: "billing@acme.com", customerID: "cust_1", owners: 1, creem: 400, wantStatus: 400, wantCalls: 1,
			wantError: "the billing provider refused this email address"},
		{name: "shared billing account", email: "billing@acme.com", customerID: "cust_1", owners: 2, wantStatus: 409,
			wantError: "this billing account also pays for another subscription; contact support to change its email"},
		{name: "email used by another billing account", email: "billing@acme.com", customerID: "cust_1", owners: 1, creem: 409, wantStatus: 409, wantCalls: 1,
			wantError: "that email already belongs to another billing account"},
		{name: "creem failure", email: "billing@acme.com", customerID: "cust_1", owners: 1, creem: 500, wantStatus: 502, wantCalls: 1,
			wantError: "failed to update invoice email"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock, err := pgxmock.NewPool()
			if err != nil {
				t.Fatal(err)
			}
			defer mock.Close()

			calls := 0
			creem := creemCustomerServer(t, tc.creem, &calls)
			h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
			notifier := &recordingNotifier{}
			h.SetInvoiceEmailNotifier(notifier)

			if tc.org {
				expectRole(mock, tc.role)
			}
			if tc.wantStatus != 403 && tc.wantError != "enter a valid email address" {
				table, id := "users", "user-123"
				if tc.org {
					table, id = "organizations", "org-123"
				}
				expectCustomer(mock, table, id, tc.customerID, tc.owners)
			}

			rec := putInvoiceEmail(t, h, tc.org, tc.email)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tc.wantStatus, rec.Code, rec.Body.String())
			}
			if calls != tc.wantCalls {
				t.Errorf("expected %d Creem calls, got %d", tc.wantCalls, calls)
			}
			if tc.wantError != "" && errorOf(t, rec) != tc.wantError {
				t.Errorf("expected error %q, got %q", tc.wantError, errorOf(t, rec))
			}
			wantNotices := ""
			if tc.wantStatus == 200 {
				var resp map[string]string
				_ = json.Unmarshal(rec.Body.Bytes(), &resp)
				if resp["invoiceEmail"] != "billing@acme.com" {
					t.Errorf("expected invoiceEmail billing@acme.com, got %v", resp)
				}
				wantNotices = "owner@acme.com->billing@acme.com"
			}
			if got := strings.Join(notifier.sent, ","); got != wantNotices {
				t.Errorf("expected notices %q, got %q", wantNotices, got)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("unmet mock expectations: %v", err)
			}
		})
	}
}

func TestGetBilling_ReturnsInvoiceEmail(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	creem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sub_1","status":"active","customer":{"id":"cust_1","email":"billing@acme.com"}}`))
	}))
	defer creem.Close()

	mock.ExpectQuery(`SELECT subscription_plan, creem_subscription_id, creem_customer_id FROM users`).
		WithArgs("user-123").
		WillReturnRows(pgxmock.NewRows([]string{"subscription_plan", "creem_subscription_id", "creem_customer_id"}).
			AddRow("pro", strPtr("sub_1"), strPtr("cust_1")))

	h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
	router := chi.NewRouter()
	router.With(injectUserID("user-123")).Get("/api/settings/billing", h.GetBilling)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/billing", nil))

	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["invoiceEmail"] != "billing@acme.com" {
		t.Errorf("expected invoiceEmail billing@acme.com, got %v", resp["invoiceEmail"])
	}
}

func strPtr(s string) *string { return &s }

type recordingNotifier struct{ sent []string }

func (n *recordingNotifier) SendInvoiceEmailChanged(_ context.Context, oldEmail, newEmail string) error {
	n.sent = append(n.sent, oldEmail+"->"+newEmail)
	return nil
}

func TestGetCustomerEmail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/customers" || r.URL.Query().Get("customer_id") != "cust_1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "cust_1", "email": "owner@acme.com"})
	}))
	defer server.Close()

	got, err := New("test-key", server.URL).GetCustomerEmail(context.Background(), "cust_1")
	if err != nil || got != "owner@acme.com" {
		t.Fatalf("expected owner@acme.com, got %q, %v", got, err)
	}
}

func TestUpdateCustomerEmail_Rejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	_, err := New("test-key", server.URL).UpdateCustomerEmail(context.Background(), "cust_1", "a@acme.com")
	if !errors.Is(err, ErrEmailRejected) {
		t.Fatalf("expected ErrEmailRejected, got %v", err)
	}
}

type failingNotifier struct{ calls int }

func (n *failingNotifier) SendInvoiceEmailChanged(context.Context, string, string) error {
	n.calls++
	return errors.New("smtp down")
}

func TestUpdateInvoiceEmail_NoticeFailureStillSucceeds(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	calls := 0
	creem := creemCustomerServer(t, 200, &calls)
	h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
	notifier := &failingNotifier{}
	h.SetInvoiceEmailNotifier(notifier)
	expectCustomer(mock, "users", "user-123", "cust_1", 1)

	rec := putInvoiceEmail(t, h, false, "billing@acme.com")

	if rec.Code != http.StatusOK || notifier.calls != 1 {
		t.Fatalf("expected 200 after one notice attempt, got %d with %d attempts", rec.Code, notifier.calls)
	}
}

func TestUpdateInvoiceEmail_CaseOnlyChangeSendsNoNotice(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	calls := 0
	creem := creemCustomerServer(t, 200, &calls)
	h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
	notifier := &recordingNotifier{}
	h.SetInvoiceEmailNotifier(notifier)
	expectCustomer(mock, "users", "user-123", "cust_1", 1)

	rec := putInvoiceEmail(t, h, false, "Owner@ACME.com")

	if rec.Code != http.StatusOK || len(notifier.sent) != 0 {
		t.Fatalf("expected 200 and no notice, got %d and %v", rec.Code, notifier.sent)
	}
}

func TestUpdateInvoiceEmail_LookupFailureSkipsUpdate(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	patches := 0
	creem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches++
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer creem.Close()
	h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
	expectCustomer(mock, "users", "user-123", "cust_1", 1)

	rec := putInvoiceEmail(t, h, false, "billing@acme.com")

	if rec.Code != http.StatusBadGateway || patches != 0 {
		t.Fatalf("expected 502 with no PATCH, got %d with %d PATCHes", rec.Code, patches)
	}
}

func TestGetOrgBilling_BillingContactIsOwnerOnly(t *testing.T) {
	creem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"sub_1","status":"active","customer":{"id":"cust_1","email":"billing@acme.com","portal_url":"https://creem.io/portal/x"}}`))
	}))
	defer creem.Close()

	for _, tc := range []struct {
		role      string
		wantShown bool
	}{{"owner", true}, {"admin", false}, {"member", false}} {
		t.Run(tc.role, func(t *testing.T) {
			mock, err := pgxmock.NewPool()
			if err != nil {
				t.Fatal(err)
			}
			defer mock.Close()
			expectRole(mock, tc.role)
			mock.ExpectQuery(`SELECT subscription_plan, creem_subscription_id, creem_customer_id FROM organizations`).
				WithArgs("org-123").
				WillReturnRows(pgxmock.NewRows([]string{"subscription_plan", "creem_subscription_id", "creem_customer_id"}).
					AddRow("pro", strPtr("sub_1"), strPtr("cust_1")))

			h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
			router := chi.NewRouter()
			router.With(injectUserID("user-123")).Get("/api/organizations/{orgId}/billing", h.GetOrgBilling)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/organizations/org-123/billing", nil))

			var resp map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			if resp["plan"] != "pro" {
				t.Errorf("expected every member to see the plan, got %v", resp["plan"])
			}
			shown := resp["invoiceEmail"] != nil && resp["portalUrl"] != nil
			hidden := resp["invoiceEmail"] == nil && resp["portalUrl"] == nil
			if (tc.wantShown && !shown) || (!tc.wantShown && !hidden) {
				t.Errorf("role %s: invoiceEmail=%v portalUrl=%v", tc.role, resp["invoiceEmail"], resp["portalUrl"])
			}
		})
	}
}

func TestGetBilling_CustomerReturnedAsID(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	creem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/customers" {
			_, _ = w.Write([]byte(`{"id":"cust_1","email":"billing@acme.com"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"sub_1","status":"active","customer":"cust_1"}`))
	}))
	defer creem.Close()

	mock.ExpectQuery(`SELECT subscription_plan, creem_subscription_id, creem_customer_id FROM users`).
		WithArgs("user-123").
		WillReturnRows(pgxmock.NewRows([]string{"subscription_plan", "creem_subscription_id", "creem_customer_id"}).
			AddRow("pro", strPtr("sub_1"), strPtr("cust_1")))

	h := NewHandlers(mock, New("test-key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "", "", "webhook-secret")
	router := chi.NewRouter()
	router.With(injectUserID("user-123")).Get("/api/settings/billing", h.GetBilling)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/billing", nil))

	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["subscriptionStatus"] != "active" || resp["invoiceEmail"] != "billing@acme.com" {
		t.Errorf("expected status and invoice email from an ID-only customer, got %v", resp)
	}
}
