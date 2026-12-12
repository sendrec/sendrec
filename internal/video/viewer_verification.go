package video

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/organization"
	"github.com/sendrec/sendrec/internal/plans"
)

// ViewerCodeSender mails the one-time code a verified email gate asks for.
type ViewerCodeSender interface {
	SendViewerCode(ctx context.Context, toEmail, code string) error
	HasBackend() bool
}

// SetViewerCodeSender enables verified email gates. Left unset, workspaces
// cannot turn verification on.
func (h *Handler) SetViewerCodeSender(s ViewerCodeSender) {
	h.viewerCodeSender = s
}

type viewerVerificationResponse struct {
	Enabled   bool `json:"enabled"`
	Available bool `json:"available"`
	// Unavailable says why it can't be turned on: "plan" (hosted Free) or
	// "email" (the server can't send mail).
	Unavailable string `json:"unavailable,omitempty"`
}

type setViewerVerificationRequest struct {
	Enabled bool `json:"enabled"`
}

// viewerVerificationSetting reads the setting for the workspace in the request:
// the organization from X-Organization-Id, otherwise the personal account.
func (h *Handler) viewerVerificationSetting(r *http.Request) (enabled bool, plan string, err error) {
	if orgID := auth.OrgIDFromContext(r.Context()); orgID != "" {
		err = h.db.QueryRow(r.Context(),
			`SELECT verify_viewer_emails, subscription_plan FROM organizations WHERE id = $1`, orgID,
		).Scan(&enabled, &plan)
		return
	}
	err = h.db.QueryRow(r.Context(),
		`SELECT verify_viewer_emails, subscription_plan FROM users WHERE id = $1`, auth.UserIDFromContext(r.Context()),
	).Scan(&enabled, &plan)
	return
}

func (h *Handler) viewerVerificationUnavailable(plan string) string {
	if h.viewerCodeSender == nil || !h.viewerCodeSender.HasBackend() {
		return "email"
	}
	// Self-hosted installs have no plans to sell, so they get every feature.
	if h.billingEnabled && !plans.IsPaid(plan) {
		return "plan"
	}
	return ""
}

func (h *Handler) GetViewerVerification(w http.ResponseWriter, r *http.Request) {
	enabled, plan, err := h.viewerVerificationSetting(r)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get viewer verification setting")
		return
	}
	unavailable := h.viewerVerificationUnavailable(plan)
	httputil.WriteJSON(w, http.StatusOK, viewerVerificationResponse{
		Enabled:     enabled,
		Available:   unavailable == "",
		Unavailable: unavailable,
	})
}

func (h *Handler) PutViewerVerification(w http.ResponseWriter, r *http.Request) {
	orgID := auth.OrgIDFromContext(r.Context())
	if orgID != "" && organization.RequireRole(w, r, "owner", "admin") == "" {
		return
	}

	var req setViewerVerificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Turning it off never needs a check: a workspace that lost its plan or
	// its mail server must still be able to stop asking viewers for codes.
	if req.Enabled {
		_, plan, err := h.viewerVerificationSetting(r)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update viewer verification setting")
			return
		}
		switch h.viewerVerificationUnavailable(plan) {
		case "email":
			httputil.WriteError(w, http.StatusConflict, "email delivery isn't configured on this server")
			return
		case "plan":
			httputil.WriteError(w, http.StatusForbidden, "verifying viewer emails needs a Pro or Business plan")
			return
		}
	}

	var err error
	if orgID != "" {
		_, err = h.db.Exec(r.Context(), `UPDATE organizations SET verify_viewer_emails = $1 WHERE id = $2`, req.Enabled, orgID)
	} else {
		_, err = h.db.Exec(r.Context(), `UPDATE users SET verify_viewer_emails = $1 WHERE id = $2`, req.Enabled, auth.UserIDFromContext(r.Context()))
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update viewer verification setting")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
