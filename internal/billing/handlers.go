package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/database"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/validate"
)

const maxWebhookBodyBytes = 64 * 1024

// billingEntity identifies which table and entity ID a billing operation targets.
// table must always be a hardcoded constant ("users" or "organizations"), never user input.
type billingEntity struct {
	table      string // "users" or "organizations"
	entityID   string
	tracksMods bool // true when the table has an updated_at column to refresh
}

var (
	userEntity = func(userID string) billingEntity {
		return billingEntity{table: "users", entityID: userID, tracksMods: false}
	}
	orgEntity = func(orgID string) billingEntity {
		return billingEntity{table: "organizations", entityID: orgID, tracksMods: true}
	}
)

type Handlers struct {
	db                   database.DBTX
	creem                *Client
	baseURL              string
	proProductID         string
	orgProProductID      string
	businessProductID    string
	orgBusinessProductID string
	webhookSecret        string
	invoiceEmailNotifier InvoiceEmailNotifier
}

// InvoiceEmailNotifier tells the previous invoice address that billing moved.
type InvoiceEmailNotifier interface {
	SendInvoiceEmailChanged(ctx context.Context, oldEmail, newEmail string) error
}

func (h *Handlers) SetInvoiceEmailNotifier(n InvoiceEmailNotifier) {
	h.invoiceEmailNotifier = n
}

func NewHandlers(db database.DBTX, creem *Client, baseURL, proProductID, orgProProductID, businessProductID, orgBusinessProductID, webhookSecret string) *Handlers {
	if orgProProductID == "" {
		orgProProductID = proProductID
	}
	if orgBusinessProductID == "" {
		orgBusinessProductID = businessProductID
	}
	return &Handlers{
		db:                   db,
		creem:                creem,
		baseURL:              baseURL,
		proProductID:         proProductID,
		orgProProductID:      orgProProductID,
		businessProductID:    businessProductID,
		orgBusinessProductID: orgBusinessProductID,
		webhookSecret:        webhookSecret,
	}
}

type checkoutPlanRequest struct {
	Plan string `json:"plan"`
}

func (h *Handlers) CreateCheckout(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())

	var req checkoutPlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	productID := h.resolveProductID(req.Plan, false)
	if productID == "" {
		if req.Plan != "pro" && req.Plan != "business" {
			httputil.WriteError(w, http.StatusBadRequest, "unsupported plan")
		} else {
			httputil.WriteError(w, http.StatusBadRequest, "plan not configured")
		}
		return
	}

	entity := userEntity(userID)

	upgraded, plan, err := h.tryUpgradeExistingSubscription(r.Context(), entity, productID)
	if err != nil {
		slog.Error("failed to upgrade subscription", "error", err, "user_id", userID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to upgrade subscription")
		return
	}
	if upgraded {
		slog.Info("subscription upgraded", "user_id", userID, "plan", plan)
		httputil.WriteJSON(w, http.StatusOK, map[string]string{"upgraded": plan})
		return
	}

	successURL := h.baseURL + "/settings?billing=success"
	checkoutURL, err := h.creem.CreateCheckout(r.Context(), productID, userID, successURL)
	if err != nil {
		slog.Error("failed to create checkout", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create checkout")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"checkoutUrl": checkoutURL})
}

func (h *Handlers) CreateOrgCheckout(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	orgID := chi.URLParam(r, "orgId")

	var role string
	err := h.db.QueryRow(r.Context(),
		"SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2",
		orgID, userID,
	).Scan(&role)
	if err != nil || role != "owner" {
		httputil.WriteError(w, http.StatusForbidden, "only org owners can manage billing")
		return
	}

	var req checkoutPlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	productID := h.resolveProductID(req.Plan, true)
	if productID == "" {
		if req.Plan != "pro" && req.Plan != "business" {
			httputil.WriteError(w, http.StatusBadRequest, "unsupported plan")
		} else {
			httputil.WriteError(w, http.StatusBadRequest, "plan not configured")
		}
		return
	}

	entity := orgEntity(orgID)

	upgraded, plan, err := h.tryUpgradeExistingSubscription(r.Context(), entity, productID)
	if err != nil {
		slog.Error("failed to upgrade org subscription", "error", err, "org_id", orgID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to upgrade subscription")
		return
	}
	if upgraded {
		slog.Info("org subscription upgraded", "org_id", orgID, "plan", plan)
		httputil.WriteJSON(w, http.StatusOK, map[string]string{"upgraded": plan})
		return
	}

	successURL := h.baseURL + "/organizations/" + orgID + "/settings?billing=success"
	metadata := map[string]string{"userId": userID, "orgId": orgID}
	checkoutURL, err := h.creem.CreateCheckoutWithMetadata(r.Context(), productID, successURL, metadata)
	if err != nil {
		slog.Error("failed to create org checkout", "error", err, "org_id", orgID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create checkout")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"checkoutUrl": checkoutURL})
}

// resolveProductID returns the product ID for the given plan and whether it is an org plan.
// Returns empty string when the plan is unknown or not configured.
func (h *Handlers) resolveProductID(plan string, org bool) string {
	switch plan {
	case "pro":
		if org {
			return h.orgProProductID
		}
		return h.proProductID
	case "business":
		if org {
			return h.orgBusinessProductID
		}
		return h.businessProductID
	default:
		return ""
	}
}

// tryUpgradeExistingSubscription checks whether the entity already has an active subscription
// and, if so, upgrades it via the Creem API and updates the database.
// Returns (upgraded, plan, error). When upgraded is false, the caller should proceed to create a new checkout.
func (h *Handlers) tryUpgradeExistingSubscription(ctx context.Context, entity billingEntity, productID string) (upgraded bool, plan string, err error) {
	var subscriptionID *string
	_ = h.db.QueryRow(ctx,
		fmt.Sprintf("SELECT creem_subscription_id FROM %s WHERE id = $1", entity.table),
		entity.entityID,
	).Scan(&subscriptionID)

	if subscriptionID == nil {
		return false, "", nil
	}

	info, err := h.creem.UpgradeSubscription(ctx, *subscriptionID, productID)
	if err != nil {
		return false, "", err
	}

	plan = h.planFromProductID(productID)
	if err := updateSubscriptionPlan(ctx, h.db, entity, plan, info.ID, ""); err != nil {
		return false, "", err
	}

	return true, plan, nil
}

type billingResponse struct {
	Plan               string  `json:"plan"`
	SubscriptionID     *string `json:"subscriptionId"`
	SubscriptionStatus *string `json:"subscriptionStatus"`
	PortalURL          *string `json:"portalUrl"`
	InvoiceEmail       *string `json:"invoiceEmail"`
}

func (h *Handlers) GetBilling(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	h.fetchAndWriteBilling(w, r, userEntity(userID), true, true)
}

func (h *Handlers) GetOrgBilling(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	orgID := chi.URLParam(r, "orgId")

	var memberRole string
	err := h.db.QueryRow(r.Context(),
		"SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2",
		orgID, userID,
	).Scan(&memberRole)
	if err != nil {
		httputil.WriteError(w, http.StatusForbidden, "not a member of this organization")
		return
	}

	// Members see the plan; the billing contact and portal link are the owner's.
	h.fetchAndWriteBilling(w, r, orgEntity(orgID), false, memberRole == "owner")
}

// fetchAndWriteBilling retrieves billing info for the entity and writes a billingResponse.
// includeSubscriptionID controls whether the subscriptionId field is populated in the response;
// includeContact controls the invoice email and portal link.
func (h *Handlers) fetchAndWriteBilling(w http.ResponseWriter, r *http.Request, entity billingEntity, includeSubscriptionID, includeContact bool) {
	var plan string
	var subscriptionID *string
	var customerID *string

	err := h.db.QueryRow(r.Context(),
		fmt.Sprintf("SELECT subscription_plan, creem_subscription_id, creem_customer_id FROM %s WHERE id = $1", entity.table),
		entity.entityID,
	).Scan(&plan, &subscriptionID, &customerID)
	if err != nil {
		slog.Error("failed to get billing info", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get billing info")
		return
	}

	resp := billingResponse{Plan: plan}
	if includeSubscriptionID {
		resp.SubscriptionID = subscriptionID
	}

	if subscriptionID != nil {
		info, err := h.creem.GetSubscription(r.Context(), *subscriptionID)
		if err != nil {
			slog.Error("failed to get subscription info", "error", err, "entity", entity.entityID)
		} else {
			if includeContact {
				h.fillBillingContact(r.Context(), &resp, info.Customer, customerID, entity)
			}
			if info.Status != "" {
				resp.SubscriptionStatus = &info.Status
			}
		}
	}

	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handlers) fillBillingContact(ctx context.Context, resp *billingResponse, customer Customer, customerID *string, entity billingEntity) {
	if customer.PortalURL != "" {
		resp.PortalURL = &customer.PortalURL
	}
	email := customer.Email
	// Creem may return the customer as a bare ID, without the email.
	if email == "" && customerID != nil && *customerID != "" {
		var err error
		if email, err = h.creem.GetCustomerEmail(ctx, *customerID); err != nil {
			slog.Error("failed to get invoice email", "error", err, "entity", entity.entityID)
		}
	}
	if email != "" {
		resp.InvoiceEmail = &email
	}
}

func (h *Handlers) CancelSubscription(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	h.cancelEntitySubscription(w, r, userEntity(userID))
}

func (h *Handlers) CancelOrgSubscription(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	orgID := chi.URLParam(r, "orgId")

	var role string
	err := h.db.QueryRow(r.Context(),
		"SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2",
		orgID, userID,
	).Scan(&role)
	if err != nil || role != "owner" {
		httputil.WriteError(w, http.StatusForbidden, "only org owners can manage billing")
		return
	}

	h.cancelEntitySubscription(w, r, orgEntity(orgID))
}

// cancelEntitySubscription fetches the active subscription for the entity and cancels it via Creem.
func (h *Handlers) cancelEntitySubscription(w http.ResponseWriter, r *http.Request, entity billingEntity) {
	var subscriptionID *string
	err := h.db.QueryRow(r.Context(),
		fmt.Sprintf("SELECT creem_subscription_id FROM %s WHERE id = $1", entity.table),
		entity.entityID,
	).Scan(&subscriptionID)
	if err != nil {
		slog.Error("failed to get subscription for cancel", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get subscription")
		return
	}

	if subscriptionID == nil {
		httputil.WriteError(w, http.StatusBadRequest, "no active subscription")
		return
	}

	if err := h.creem.CancelSubscription(r.Context(), *subscriptionID); err != nil {
		slog.Error("failed to cancel subscription", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to cancel subscription")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

type invoiceEmailRequest struct {
	Email string `json:"email"`
}

func (h *Handlers) UpdateInvoiceEmail(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	h.updateEntityInvoiceEmail(w, r, userEntity(userID))
}

func (h *Handlers) UpdateOrgInvoiceEmail(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromContext(r.Context())
	orgID := chi.URLParam(r, "orgId")

	var role string
	err := h.db.QueryRow(r.Context(),
		"SELECT role FROM organization_members WHERE organization_id = $1 AND user_id = $2",
		orgID, userID,
	).Scan(&role)
	if err != nil || role != "owner" {
		httputil.WriteError(w, http.StatusForbidden, "only org owners can manage billing")
		return
	}

	h.updateEntityInvoiceEmail(w, r, orgEntity(orgID))
}

// updateEntityInvoiceEmail changes the Creem customer's email, which is where
// receipts and invoices go. Creem stays the source of truth; nothing is stored
// here.
func (h *Handlers) updateEntityInvoiceEmail(w http.ResponseWriter, r *http.Request, entity billingEntity) {
	var req invoiceEmailRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	email := strings.TrimSpace(req.Email)
	if msg := validate.Email(email); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg)
		return
	}

	var customerID *string
	err := h.db.QueryRow(r.Context(),
		fmt.Sprintf("SELECT creem_customer_id FROM %s WHERE id = $1", entity.table),
		entity.entityID,
	).Scan(&customerID)
	if err != nil {
		slog.Error("failed to get billing customer", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get billing info")
		return
	}
	if customerID == nil || *customerID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "there is no billing account yet: receipts go to the email you enter at checkout")
		return
	}

	// Creem keeps one customer per email, so a personal and a workspace
	// subscription bought with the same email share it. Changing it here would
	// silently redirect the other subscription's invoices too.
	var owners int64
	err = h.db.QueryRow(r.Context(),
		"SELECT (SELECT count(*) FROM users WHERE creem_customer_id = $1) + (SELECT count(*) FROM organizations WHERE creem_customer_id = $1)",
		*customerID,
	).Scan(&owners)
	if err != nil {
		slog.Error("failed to check billing customer owners", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get billing info")
		return
	}
	if owners > 1 {
		httputil.WriteError(w, http.StatusConflict, "this billing account also pays for another subscription; contact support to change its email")
		return
	}

	// Once the PATCH is sent, a closed tab must not turn an applied change into
	// an error with no notice. The Creem client has its own timeout.
	ctx := context.WithoutCancel(r.Context())
	previous, err := h.creem.GetCustomerEmail(ctx, *customerID)
	if err != nil {
		slog.Error("failed to read invoice email", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusBadGateway, "failed to update invoice email")
		return
	}

	stored, err := h.creem.UpdateCustomerEmail(ctx, *customerID, email)
	if errors.Is(err, ErrEmailTaken) {
		httputil.WriteError(w, http.StatusConflict, "that email already belongs to another billing account")
		return
	}
	if errors.Is(err, ErrEmailRejected) {
		httputil.WriteError(w, http.StatusBadRequest, "the billing provider refused this email address")
		return
	}
	if err != nil {
		slog.Error("failed to update invoice email", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusBadGateway, "failed to update invoice email")
		return
	}

	if h.invoiceEmailNotifier != nil && previous != "" && !strings.EqualFold(previous, stored) {
		notifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := h.invoiceEmailNotifier.SendInvoiceEmailChanged(notifyCtx, previous, stored); err != nil {
			slog.Error("failed to notify previous invoice email", "error", err, "entity", entity.entityID)
		}
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"invoiceEmail": stored})
}

type webhookPayload struct {
	ID        string        `json:"id"`
	EventType string        `json:"eventType"`
	CreatedAt int64         `json:"created_at"`
	Object    webhookObject `json:"object"`
}

type webhookObject struct {
	ID       string          `json:"id"`
	Product  webhookProduct  `json:"product"`
	Customer webhookCustomer `json:"customer"`
	Metadata webhookMetadata `json:"metadata"`
	// Refunds embed their payment and subscription. Other objects may name
	// either by its bare ID, so these are decoded only for refunds.
	Transaction  json.RawMessage `json:"transaction"`
	Subscription json.RawMessage `json:"subscription"`
}

type webhookTransaction struct {
	AmountPaid     int64 `json:"amount_paid"`
	RefundedAmount int64 `json:"refunded_amount"`
}

type webhookSubscription struct {
	ID       string          `json:"id"`
	Status   string          `json:"status"`
	Metadata webhookMetadata `json:"metadata"`
}

type webhookProduct struct {
	ID string `json:"id"`
}

type webhookCustomer struct {
	ID string `json:"id"`
}

type webhookMetadata struct {
	UserID string `json:"userId"`
	OrgID  string `json:"orgId"`
}

func (o webhookObject) refund() (sub webhookSubscription, paid webhookTransaction, err error) {
	if err := json.Unmarshal(o.Subscription, &sub); err != nil {
		return sub, paid, fmt.Errorf("decode refunded subscription: %w", err)
	}
	if err := json.Unmarshal(o.Transaction, &paid); err != nil {
		return sub, paid, fmt.Errorf("decode refunded transaction: %w", err)
	}
	return sub, paid, nil
}

func (h *Handlers) Webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "failed to read body")
		return
	}

	signature := r.Header.Get("creem-signature")
	if !h.verifySignature(body, signature) {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	var payload webhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid payload")
		return
	}

	if payload.ID == "" {
		slog.Warn("webhook: missing event ID", "event_type", payload.EventType)
		w.WriteHeader(http.StatusOK)
		return
	}

	replaced, err := h.applyEvent(r.Context(), payload, body)
	if err != nil {
		// Creem retries on an error, and nothing was saved, so the retry is
		// processed from scratch.
		slog.Error("webhook: failed to apply event", "error", err, "event_id", payload.ID, "event_type", payload.EventType)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to process webhook")
		return
	}
	if replaced != "" {
		if err := h.creem.CancelSubscription(r.Context(), replaced); err != nil {
			slog.Error("webhook: failed to cancel the replaced subscription, the customer may be charged twice", "error", err, "old_sub", replaced, "event_id", payload.ID)
		}
	}
	w.WriteHeader(http.StatusOK)
}

// applyEvent records the event and makes the plan change it calls for in one
// transaction: an event recorded without its change would be skipped as a
// duplicate when Creem retries it. It returns the ID of a subscription the
// event replaced, which the caller cancels.
func (h *Handlers) applyEvent(ctx context.Context, payload webhookPayload, body []byte) (replaced string, err error) {
	pool, ok := h.db.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return "", errors.New("database does not support transactions")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	metadata := payload.Object.Metadata
	var refunded webhookSubscription
	var payment webhookTransaction
	if payload.EventType == "refund.created" {
		if refunded, payment, err = payload.Object.refund(); err != nil {
			// A refund for something other than a subscription has no plan to end.
			slog.Warn("webhook: refund without a subscription", "error", err, "event_id", payload.ID)
		}
		metadata = refunded.Metadata
	}

	duplicate, err := recordEvent(ctx, tx, payload, metadata.UserID, body)
	if err != nil {
		return "", fmt.Errorf("record event: %w", err)
	}
	if duplicate {
		slog.Info("webhook: duplicate event ignored", "event_id", payload.ID, "event_type", payload.EventType)
		return "", nil
	}

	userID, orgID := metadata.UserID, metadata.OrgID
	entity := webhookEntity(userID, orgID)

	switch {
	case userID == "" && orgID == "":
		slog.Warn("webhook: missing userId and orgId in metadata", "event_type", payload.EventType, "event_id", payload.ID)
	case payload.EventType == "subscription.active" || payload.EventType == "subscription.paid":
		replaced, err = h.activateSubscription(ctx, tx, entity, payload)
	case payload.EventType == "subscription.canceled" || payload.EventType == "subscription.scheduled_cancel":
		slog.Info("webhook: subscription cancel requested, keeping plan until expiry", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
	case payload.EventType == "subscription.expired":
		err = endSubscription(ctx, tx, entity, payload.Object.ID)
	case payload.EventType == "subscription.past_due":
		slog.Warn("webhook: subscription past due, payment retrying", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
	case payload.EventType == "refund.created":
		// A partial refund, or one on a subscription that goes on, leaves a
		// customer who is still paying.
		if refunded.Status != "canceled" || payment.RefundedAmount < payment.AmountPaid {
			slog.Warn("webhook: refund leaves the plan in place", "user_id", userID, "org_id", orgID, "event_id", payload.ID, "subscription_status", refunded.Status)
			break
		}
		err = endSubscription(ctx, tx, entity, refunded.ID)
	case payload.EventType == "dispute.created":
		slog.Error("webhook: dispute created, manual review needed", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
	default:
		slog.Warn("webhook: unhandled event", "event_type", payload.EventType, "event_id", payload.ID)
	}
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return replaced, nil
}

// activateSubscription gives the entity the plan it paid for and returns the
// ID of the different subscription it had before, if any.
func (h *Handlers) activateSubscription(ctx context.Context, db database.DBTX, entity billingEntity, payload webhookPayload) (replaced string, err error) {
	plan := h.planFromProductID(payload.Object.Product.ID)
	if plan == "" {
		slog.Warn("webhook: unknown product ID", "product_id", payload.Object.Product.ID)
		return "", nil
	}

	var oldSubID *string
	err = db.QueryRow(ctx,
		fmt.Sprintf("SELECT creem_subscription_id FROM %s WHERE id = $1 FOR UPDATE", entity.table),
		entity.entityID,
	).Scan(&oldSubID)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Error("webhook: payment for an account that does not exist", "entity", entity.entityID, "event_id", payload.ID)
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read current subscription: %w", err)
	}
	if err := updateSubscriptionPlan(ctx, db, entity, plan, payload.Object.ID, payload.Object.Customer.ID); err != nil {
		return "", fmt.Errorf("update subscription: %w", err)
	}
	if oldSubID != nil && *oldSubID != payload.Object.ID {
		return *oldSubID, nil
	}
	return "", nil
}

// endSubscription downgrades the entity to free if this is its current
// subscription: a replaced one ending must not take away the plan its
// successor pays for. It preserves creem_subscription_id and creem_customer_id
// for audit trail and potential re-subscription.
func endSubscription(ctx context.Context, db database.DBTX, entity billingEntity, subscriptionID string) error {
	set := "subscription_plan = $1"
	if entity.tracksMods {
		set += ", updated_at = now()"
	}
	tag, err := db.Exec(ctx,
		fmt.Sprintf("UPDATE %s SET %s WHERE id = $2 AND creem_subscription_id = $3", entity.table, set),
		"free", entity.entityID, subscriptionID)
	if err != nil {
		return fmt.Errorf("downgrade to free: %w", err)
	}
	if tag.RowsAffected() == 0 {
		slog.Info("webhook: subscription that ended is not the current one, keeping the plan", "entity", entity.entityID, "subscription_id", subscriptionID)
	}
	return nil
}

// webhookEntity selects the org entity when orgID is set, otherwise the user entity.
func webhookEntity(userID, orgID string) billingEntity {
	if orgID != "" {
		return orgEntity(orgID)
	}
	return userEntity(userID)
}

// updateSubscriptionPlan writes plan and subscription/customer IDs to the entity's table.
// When customerID is empty the creem_customer_id column is not updated.
func updateSubscriptionPlan(ctx context.Context, db database.DBTX, entity billingEntity, plan, subscriptionID, customerID string) error {
	var query string
	var args []any

	if customerID != "" && entity.tracksMods {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1, creem_subscription_id = $2, creem_customer_id = $3, updated_at = now() WHERE id = $4", entity.table)
		args = []any{plan, subscriptionID, customerID, entity.entityID}
	} else if customerID != "" {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1, creem_subscription_id = $2, creem_customer_id = $3 WHERE id = $4", entity.table)
		args = []any{plan, subscriptionID, customerID, entity.entityID}
	} else if entity.tracksMods {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1, creem_subscription_id = $2, updated_at = now() WHERE id = $3", entity.table)
		args = []any{plan, subscriptionID, entity.entityID}
	} else {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1, creem_subscription_id = $2 WHERE id = $3", entity.table)
		args = []any{plan, subscriptionID, entity.entityID}
	}

	_, err := db.Exec(ctx, query, args...)
	return err
}

func (h *Handlers) verifySignature(body []byte, signature string) bool {
	// Without a secret every caller can compute HMAC-SHA256(body, "") and forge
	// a valid billing event, so fail closed rather than authenticate nobody.
	if h.webhookSecret == "" {
		return false
	}

	mac := hmac.New(sha256.New, []byte(h.webhookSecret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}

func (h *Handlers) planFromProductID(productID string) string {
	if productID == h.businessProductID || (h.orgBusinessProductID != "" && productID == h.orgBusinessProductID) {
		return "business"
	}
	if productID == h.proProductID || (h.orgProProductID != "" && productID == h.orgProProductID) {
		return "pro"
	}
	return ""
}

func recordEvent(ctx context.Context, db database.DBTX, payload webhookPayload, metadataUserID string, body []byte) (duplicate bool, err error) {
	var userID *string
	if metadataUserID != "" {
		userID = &metadataUserID
	}

	createdAt := time.UnixMilli(payload.CreatedAt)

	tag, err := db.Exec(ctx,
		`INSERT INTO creem_webhook_events (event_id, event_type, user_id, payload, created_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (event_id) DO NOTHING`,
		payload.ID, payload.EventType, userID, body, createdAt,
	)
	if err != nil {
		return false, err
	}

	return tag.RowsAffected() == 0, nil
}
