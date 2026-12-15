package billing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sendrec/sendrec/internal/database"
)

// webhookFixture sends signed Creem events for one user to a real database.
type webhookFixture struct {
	handlers *Handlers
	db       *database.DB
	userID   string
	run      string
	canceled []string
}

func newWebhookFixture(t *testing.T) *webhookFixture {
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
	f := &webhookFixture{db: db, run: strconv.FormatInt(time.Now().UnixNano(), 36)}
	creem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.canceled = append(f.canceled, strings.Split(r.URL.Path, "/")[3])
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(creem.Close)
	f.handlers = NewHandlers(db.Pool, New("key", creem.URL), "https://app.sendrec.eu", "prod_pro", "", "prod_business", "", "webhook-secret")
	if err := db.Pool.QueryRow(ctx, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'Payer') RETURNING id`,
		"billing-"+f.run+"@example.com").Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *webhookFixture) send(t *testing.T, event, eventType string, object map[string]any) {
	t.Helper()
	body, signature := signPayload(t, map[string]any{
		"id": event + "-" + f.run, "eventType": eventType, "created_at": time.Now().UnixMilli(), "object": object,
	})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
	req.Header.Set("creem-signature", signature)
	rec := httptest.NewRecorder()
	f.handlers.Webhook(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status = %d: %s", event, rec.Code, rec.Body)
	}
}

func (f *webhookFixture) subscription(id string) map[string]any {
	return map[string]any{
		"id": id, "object": "subscription",
		"product":  map[string]any{"id": "prod_pro"},
		"customer": map[string]any{"id": "cust_1"},
		"metadata": map[string]any{"userId": f.userID},
	}
}

// refund follows Creem's documented refund.created object, which nests the
// subscription and its metadata.
func (f *webhookFixture) refund(subID, status string, paid, refunded int) map[string]any {
	return map[string]any{
		"id": "ref_1", "object": "refund", "status": "succeeded", "refund_amount": refunded,
		"transaction": map[string]any{"id": "tran_1", "amount_paid": paid, "refunded_amount": refunded, "subscription": subID},
		"subscription": map[string]any{
			"id": subID, "status": status, "product": "prod_pro", "customer": "cust_1",
			"metadata": map[string]any{"userId": f.userID},
		},
		"customer": map[string]any{"id": "cust_1"},
	}
}

func (f *webhookFixture) expectPlan(t *testing.T, want string) {
	t.Helper()
	var got string
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT subscription_plan FROM users WHERE id = $1`, f.userID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("plan = %q, want %q", got, want)
	}
}

func TestWebhookDB_OnlyTheCurrentSubscriptionEndsThePlan(t *testing.T) {
	f := newWebhookFixture(t)
	f.send(t, "e1", "subscription.active", f.subscription("sub_old"))
	f.send(t, "e2", "subscription.active", f.subscription("sub_new"))
	if len(f.canceled) != 1 || f.canceled[0] != "sub_old" {
		t.Fatalf("canceled = %v, want the replaced subscription", f.canceled)
	}

	f.send(t, "e3", "subscription.expired", f.subscription("sub_old"))
	f.expectPlan(t, "pro")
	f.send(t, "e4", "subscription.expired", f.subscription("sub_new"))
	f.expectPlan(t, "free")
}

func TestWebhookDB_RefundEndsThePlanWithItsSubscription(t *testing.T) {
	f := newWebhookFixture(t)
	f.send(t, "e1", "subscription.active", f.subscription("sub_1"))

	f.send(t, "e2", "refund.created", f.refund("sub_1", "canceled", 1000, 200))
	f.expectPlan(t, "pro")
	f.send(t, "e3", "refund.created", f.refund("sub_1", "active", 1000, 1000))
	f.expectPlan(t, "pro")
	f.send(t, "e4", "refund.created", f.refund("sub_other", "canceled", 1000, 1000))
	f.expectPlan(t, "pro")
	f.send(t, "e5", "refund.created", f.refund("sub_1", "canceled", 1000, 1000))
	f.expectPlan(t, "free")
}

// Creem retries an event that got an error. It must find the event unrecorded,
// or the payment never reaches the account.
func TestWebhookDB_FailedEventIsAppliedOnRetry(t *testing.T) {
	f := newWebhookFixture(t)
	ctx := context.Background()
	constraint := "test_reject_" + f.run
	if _, err := f.db.Pool.Exec(ctx, `ALTER TABLE users ADD CONSTRAINT `+constraint+` CHECK (id <> '`+f.userID+`' OR subscription_plan = 'free') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		if _, err := f.db.Pool.Exec(ctx, `ALTER TABLE users DROP CONSTRAINT IF EXISTS `+constraint); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(drop)

	body, signature := signPayload(t, map[string]any{
		"id": "e1-" + f.run, "eventType": "subscription.paid", "created_at": time.Now().UnixMilli(), "object": f.subscription("sub_1"),
	})
	deliver := func() int {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
		req.Header.Set("creem-signature", signature)
		rec := httptest.NewRecorder()
		f.handlers.Webhook(rec, req)
		return rec.Code
	}
	if code := deliver(); code != http.StatusInternalServerError {
		t.Fatalf("failing delivery: status = %d, want 500", code)
	}
	drop()
	if code := deliver(); code != http.StatusOK {
		t.Fatalf("retry: status = %d", code)
	}
	f.expectPlan(t, "pro")
}
