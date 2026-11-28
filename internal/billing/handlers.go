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
	if err := h.updateSubscriptionPlan(ctx, entity, plan, info.ID, ""); err != nil {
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

	duplicate, err := h.recordEvent(r.Context(), payload, body)
	if err != nil {
		slog.Error("webhook: failed to record event", "error", err, "event_id", payload.ID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to process webhook")
		return
	}
	if duplicate {
		slog.Info("webhook: duplicate event ignored", "event_id", payload.ID, "event_type", payload.EventType)
		w.WriteHeader(http.StatusOK)
		return
	}

	userID := payload.Object.Metadata.UserID
	orgID := payload.Object.Metadata.OrgID

	if userID == "" && orgID == "" {
		slog.Warn("webhook: missing userId and orgId in metadata", "event_type", payload.EventType, "event_id", payload.ID)
		w.WriteHeader(http.StatusOK)
		return
	}

	switch payload.EventType {
	case "subscription.active", "subscription.paid":
		h.handleSubscriptionActivated(r, w, payload, userID, orgID)
	case "subscription.canceled", "subscription.scheduled_cancel":
		slog.Info("webhook: subscription cancel requested, keeping plan until expiry", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
		w.WriteHeader(http.StatusOK)
	case "subscription.expired":
		h.handleSubscriptionCanceled(r, w, userID, orgID)
	case "subscription.past_due":
		slog.Warn("webhook: subscription past due, payment retrying", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
		w.WriteHeader(http.StatusOK)
	case "refund.created":
		h.handleSubscriptionCanceled(r, w, userID, orgID)
	case "dispute.created":
		slog.Error("webhook: dispute created, manual review needed", "user_id", userID, "org_id", orgID, "event_id", payload.ID)
		w.WriteHeader(http.StatusOK)
	default:
		slog.Warn("webhook: unhandled event", "event_type", payload.EventType, "event_id", payload.ID)
		w.WriteHeader(http.StatusOK)
	}
}

func (h *Handlers) handleSubscriptionActivated(r *http.Request, w http.ResponseWriter, payload webhookPayload, userID, orgID string) {
	plan := h.planFromProductID(payload.Object.Product.ID)
	if plan == "" {
		slog.Warn("webhook: unknown product ID", "product_id", payload.Object.Product.ID)
		w.WriteHeader(http.StatusOK)
		return
	}

	entity := webhookEntity(userID, orgID)

	// Cancel the previous subscription when upgrading to a higher plan.
	var oldSubID *string
	_ = h.db.QueryRow(r.Context(),
		fmt.Sprintf("SELECT creem_subscription_id FROM %s WHERE id = $1", entity.table),
		entity.entityID,
	).Scan(&oldSubID)
	if oldSubID != nil && *oldSubID != payload.Object.ID {
		if err := h.creem.CancelSubscription(r.Context(), *oldSubID); err != nil {
			slog.Warn("failed to cancel old subscription", "error", err, "old_sub", *oldSubID, "entity", entity.entityID)
		}
	}

	if err := h.updateSubscriptionPlan(r.Context(), entity, plan, payload.Object.ID, payload.Object.Customer.ID); err != nil {
		slog.Error("failed to update subscription", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update subscription")
		return
	}

	w.WriteHeader(http.StatusOK)
}

// handleSubscriptionCanceled downgrades to free but preserves creem_subscription_id
// and creem_customer_id for audit trail and potential re-subscription.
func (h *Handlers) handleSubscriptionCanceled(r *http.Request, w http.ResponseWriter, userID, orgID string) {
	entity := webhookEntity(userID, orgID)

	var query string
	if entity.tracksMods {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1, updated_at = now() WHERE id = $2", entity.table)
	} else {
		query = fmt.Sprintf("UPDATE %s SET subscription_plan = $1 WHERE id = $2", entity.table)
	}

	_, err := h.db.Exec(r.Context(), query, "free", entity.entityID)
	if err != nil {
		slog.Error("failed to downgrade subscription to free", "error", err, "entity", entity.entityID)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update subscription")
		return
	}

	w.WriteHeader(http.StatusOK)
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
func (h *Handlers) updateSubscriptionPlan(ctx context.Context, entity billingEntity, plan, subscriptionID, customerID string) error {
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

	_, err := h.db.Exec(ctx, query, args...)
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

func (h *Handlers) recordEvent(ctx context.Context, payload webhookPayload, body []byte) (duplicate bool, err error) {
	var userID *string
	if uid := payload.Object.Metadata.UserID; uid != "" {
		userID = &uid
	}

	createdAt := time.UnixMilli(payload.CreatedAt)

	tag, err := h.db.Exec(ctx,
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
