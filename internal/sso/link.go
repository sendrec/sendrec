package sso

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/httputil"
)

const (
	linkCookieName = "sso_link"
	linkCookiePath = "/api/auth/sso/link"
	linkTokenType  = "sso_link"
	linkDuration   = 10 * time.Minute
)

// errConfirmLink means the account belongs to its user rather than to the
// workspace, so they have to agree before the workspace can sign them in.
var errConfirmLink = errors.New("confirm your password to connect single sign-on")

type linkClaims struct {
	TokenType  string `json:"type"`
	UserID     string `json:"userId"`
	OrgID      string `json:"orgId"`
	ExternalID string `json:"externalId"`
	Email      string `json:"email"`
	jwt.RegisteredClaims
}

// finishOrgSignIn turns an identity asserted by a workspace's own provider into
// a session, or sends the owner of an existing account to confirm the link.
func (h *Handler) finishOrgSignIn(w http.ResponseWriter, r *http.Request, orgID string, info *UserInfo) {
	// Use orgID as the provider name for external_identities.
	userID, err := h.resolveUser(r.Context(), orgID, info, false)
	if errors.Is(err, errConfirmLink) {
		h.redirectToConfirmLink(w, r, linkClaims{UserID: userID, OrgID: orgID, ExternalID: info.ExternalID, Email: info.Email})
		return
	}
	if err != nil {
		slog.Error("sso: org resolve user failed", "orgID", orgID, "error", err)
		h.redirectWithError(w, r, err.Error())
		return
	}

	h.addOrgMember(r, orgID, userID)

	accessToken, refreshToken, err := auth.IssueTokens(r.Context(), h.db, h.jwtSecret, userID)
	if err != nil {
		slog.Error("sso: org issue tokens failed", "error", err)
		h.redirectWithError(w, r, "failed to create session")
		return
	}

	auth.SetRefreshTokenCookie(w, refreshToken, h.secureCookies)
	http.Redirect(w, r, h.baseURL+"/login?sso_token="+url.QueryEscape(accessToken), http.StatusFound)
}

func (h *Handler) addOrgMember(r *http.Request, orgID, userID string) {
	if _, err := h.db.Exec(r.Context(),
		"INSERT INTO organization_members (organization_id, user_id, role) VALUES ($1, $2, 'member') ON CONFLICT DO NOTHING",
		orgID, userID,
	); err != nil {
		slog.Error("sso: failed to add org member", "orgID", orgID, "userID", userID, "error", err)
	}
}

func (h *Handler) redirectToConfirmLink(w http.ResponseWriter, r *http.Request, claims linkClaims) {
	claims.TokenType = linkTokenType
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(linkDuration))
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(h.jwtSecret))
	if err != nil {
		slog.Error("sso: failed to sign link token", "error", err)
		h.redirectWithError(w, r, "authentication failed")
		return
	}
	// A cookie, not a URL parameter: only the browser that signed in at the
	// identity provider may complete the link.
	h.setLinkCookie(w, token, int(linkDuration/time.Second))
	http.Redirect(w, r, h.baseURL+"/login/connect", http.StatusFound)
}

func (h *Handler) setLinkCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     linkCookieName,
		Value:    value,
		Path:     linkCookiePath,
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

func (h *Handler) pendingLink(w http.ResponseWriter, r *http.Request) (*linkClaims, bool) {
	claims := &linkClaims{}
	cookie, err := r.Cookie(linkCookieName)
	if err == nil {
		_, err = jwt.ParseWithClaims(cookie.Value, claims, func(*jwt.Token) (any, error) {
			return []byte(h.jwtSecret), nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	}
	if err != nil || claims.TokenType != linkTokenType {
		httputil.WriteError(w, http.StatusBadRequest, "this sign-in has expired; start again from the login page")
		return nil, false
	}
	return claims, true
}

// PendingLink describes the link waiting for confirmation in this browser.
func (h *Handler) PendingLink(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.pendingLink(w, r)
	if !ok {
		return
	}
	var email, workspace string
	if err := h.db.QueryRow(r.Context(),
		"SELECT u.email, o.name FROM users u, organizations o WHERE u.id = $1 AND o.id = $2",
		claims.UserID, claims.OrgID,
	).Scan(&email, &workspace); err != nil {
		slog.Error("sso: failed to load pending link", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to load sign-in")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"email": email, "workspace": workspace})
}

// ConfirmLink links the workspace's identity to an existing account once its
// owner proves the password, and signs them in.
func (h *Handler) ConfirmLink(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.pendingLink(w, r)
	if !ok {
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var hash string
	if err := h.db.QueryRow(r.Context(),
		"SELECT password FROM users WHERE id = $1", claims.UserID,
	).Scan(&hash); err != nil {
		slog.Error("sso: failed to load user for link", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to connect single sign-on")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)) != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "incorrect password")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"INSERT INTO external_identities (user_id, provider, external_id, email) VALUES ($1, $2, $3, $4) ON CONFLICT (provider, external_id) DO NOTHING",
		claims.UserID, claims.OrgID, claims.ExternalID, claims.Email,
	); err != nil {
		slog.Error("sso: failed to link identity", "orgID", claims.OrgID, "userID", claims.UserID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to connect single sign-on")
		return
	}
	h.addOrgMember(r, claims.OrgID, claims.UserID)

	accessToken, refreshToken, err := auth.IssueTokens(r.Context(), h.db, h.jwtSecret, claims.UserID)
	if err != nil {
		slog.Error("sso: link issue tokens failed", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	h.setLinkCookie(w, "", -1)
	auth.SetRefreshTokenCookie(w, refreshToken, h.secureCookies)
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"accessToken": accessToken})
}
