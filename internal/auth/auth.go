package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sendrec/sendrec/internal/database"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/languages"
	"github.com/sendrec/sendrec/internal/validate"
	"golang.org/x/crypto/bcrypt"
)

type contextKey string

const userIDKey contextKey = "userID"
const orgIDKey contextKey = "orgID"
const orgRoleKey contextKey = "orgRole"

type EmailSender interface {
	SendPasswordReset(ctx context.Context, toEmail, toName, resetLink string) error
	SendConfirmation(ctx context.Context, toEmail, toName, confirmLink string) error
	SendWelcome(ctx context.Context, toEmail, toName, dashboardURL string) error
	HasBackend() bool
}

type Handler struct {
	db                  database.DBTX
	jwtSecret           string
	secureCookies       bool
	emailSender         EmailSender
	baseURL             string
	registrationEnabled bool
}

func NewHandler(db database.DBTX, jwtSecret string, secureCookies bool) *Handler {
	return &Handler{db: db, jwtSecret: jwtSecret, secureCookies: secureCookies, registrationEnabled: true}
}

func (h *Handler) SetRegistrationEnabled(enabled bool) {
	h.registrationEnabled = enabled
}

func (h *Handler) SetEmailSender(sender EmailSender, baseURL string) {
	h.emailSender = sender
	h.baseURL = baseURL
}

type registerRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	// InviteToken is the raw workspace invite token. It authorizes this one
	// email to register while public registration is disabled.
	InviteToken string `json:"inviteToken"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type tokenResponse struct {
	AccessToken string `json:"accessToken"`
}

type forgotPasswordRequest struct {
	Email string `json:"email"`
}

type messageResponse struct {
	Message string `json:"message"`
}

type registerResponse struct {
	Message                   string `json:"message"`
	RequiresEmailConfirmation bool   `json:"requiresEmailConfirmation"`
	EmailDeliveryFailed       bool   `json:"emailDeliveryFailed,omitempty"`
}

const resetTokenExpiry = 1 * time.Hour
const confirmTokenExpiry = 24 * time.Hour

func generateSecureToken() (raw string, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate random bytes: %w", err)
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(raw))
	hash = hex.EncodeToString(h[:])
	return raw, hash, nil
}

// timingEqualizerHash is a real bcrypt hash of a value no one can log in with.
// Comparing against it on the unknown-email path costs the same as comparing a
// genuine one, so login latency no longer reveals whether an account exists.
// Computed once, on first use, at the same cost as stored password hashes.
var timingEqualizerHash = sync.OnceValue(func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("sendrec/login-timing-equalizer"), bcrypt.DefaultCost)
	if err != nil {
		// Fall back to a non-matching value; a malformed hash still costs a
		// comparison, and login correctness does not depend on this.
		return []byte("$2a$10$invalid")
	}
	return hash
})

func hashToken(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// invitedEmail returns the address a pending workspace invite authorizes to
// create an account while public registration is off. The lookup is scoped to
// the invited address, so a leaked token cannot onboard anyone else, and
// expired, revoked or already accepted invites match nothing.
//
// It returns the stored spelling rather than the requested one: users.email is
// case-sensitive UNIQUE, so provisioning under the invited spelling makes every
// case variant of a replayed token collide on that index instead of creating a
// second account.
func (h *Handler) invitedEmail(ctx context.Context, rawToken, email string) (string, bool) {
	if rawToken == "" {
		return "", false
	}
	var invited string
	err := h.db.QueryRow(ctx,
		`SELECT email FROM organization_invites
		 WHERE token_hash = $1 AND accepted_at IS NULL AND expires_at > now() AND lower(email) = lower($2)`,
		hashToken(rawToken), email,
	).Scan(&invited)
	if err != nil {
		return "", false
	}
	return invited, true
}

// inviteAcceptPath is the web route that accepts a workspace invite.
func inviteAcceptPath(rawToken string) string {
	return "/invites/accept?token=" + url.QueryEscape(rawToken)
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// SendInvite trims the invited address, so trim here too or a stray space
	// turns a genuine invite into "registration is disabled".
	req.Email = strings.TrimSpace(req.Email)

	if !h.registrationEnabled {
		invited, ok := h.invitedEmail(r.Context(), req.InviteToken, req.Email)
		if !ok {
			httputil.WriteError(w, http.StatusForbidden, "registration is disabled")
			return
		}
		req.Email = invited
	}

	if req.Email == "" || req.Password == "" || req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "email, password, and name are required")
		return
	}

	if _, err := mail.ParseAddress(req.Email); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid email address")
		return
	}

	if msg := validate.Name(req.Name); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg)
		return
	}

	if msg := validate.Password(req.Password); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg)
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	// autoVerify: when no email backend is configured, skip the confirmation
	// flow so the user can sign in immediately. The non-autoVerify branch below
	// relies on the inverse invariant (emailSender != nil && HasBackend()).
	autoVerify := h.emailSender == nil || !h.emailSender.HasBackend()

	var userID string
	err = h.db.QueryRow(r.Context(),
		"INSERT INTO users (email, password, name, email_verified) VALUES ($1, $2, $3, $4) RETURNING id",
		req.Email, string(hashedPassword), req.Name, autoVerify,
	).Scan(&userID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			httputil.WriteError(w, http.StatusConflict, "An account with this email already exists")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create user")
		return
	}

	if autoVerify {
		httputil.WriteJSON(w, http.StatusCreated, registerResponse{
			Message:                   "Account created. You can sign in now.",
			RequiresEmailConfirmation: false,
		})
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE email_confirmations SET used_at = now() WHERE user_id = $1 AND used_at IS NULL",
		userID,
	); err != nil {
		slog.Error("register: failed to invalidate old confirmation tokens", "error", err)
	}

	rawToken, tokenHash, err := generateSecureToken()
	if err != nil {
		slog.Error("register: failed to generate confirmation token", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create account")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"INSERT INTO email_confirmations (token_hash, user_id, expires_at) VALUES ($1, $2, $3)",
		tokenHash, userID, time.Now().Add(confirmTokenExpiry),
	); err != nil {
		slog.Error("register: failed to store confirmation token", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create account")
		return
	}

	confirmLink := h.baseURL + "/confirm-email?token=" + rawToken
	if req.InviteToken != "" {
		// Bring the invite along, or confirming the address drops the user on an
		// empty dashboard and the workspace they were invited to is never joined.
		// The path is fixed here; only the token comes from the request.
		confirmLink += "&redirect=" + url.QueryEscape(inviteAcceptPath(req.InviteToken))
	}
	// Unlike reset and resend, this path has already said the account is new,
	// so reporting the failure reveals nothing and spares a wait for mail
	// that will never come.
	if err := h.emailSender.SendConfirmation(r.Context(), req.Email, req.Name, confirmLink); err != nil {
		slog.Error("register: failed to send confirmation email", "error", err)
		httputil.WriteJSON(w, http.StatusCreated, registerResponse{
			Message:                   "Account created, but the confirmation email couldn't be sent. Try resending it.",
			RequiresEmailConfirmation: true,
			EmailDeliveryFailed:       true,
		})
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, registerResponse{
		Message:                   "Account created. Check your email to confirm your address.",
		RequiresEmailConfirmation: true,
	})
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Email == "" || req.Password == "" {
		httputil.WriteError(w, http.StatusBadRequest, "email and password are required")
		return
	}

	var userID, hashedPassword string
	var emailVerified bool
	err := h.db.QueryRow(r.Context(),
		"SELECT id, password, email_verified FROM users WHERE email = $1", req.Email,
	).Scan(&userID, &hashedPassword, &emailVerified)
	if err != nil {
		// Returning here without hashing made an unknown address answer ~60ms
		// faster than a wrong password, which enumerates accounts regardless of
		// the identical response body (SR-09). Pay the same bcrypt cost.
		_ = bcrypt.CompareHashAndPassword(timingEqualizerHash(), []byte(req.Password))
		httputil.WriteError(w, http.StatusUnauthorized, "invalid email or password")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(req.Password)); err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid email or password")
		return
	}

	if !emailVerified {
		httputil.WriteJSON(w, http.StatusForbidden, map[string]string{
			"error": "email_not_verified",
		})
		return
	}

	// Check SSO enforcement
	var enforcedOrgID, enforcedOrgName string
	err = h.db.QueryRow(r.Context(),
		`SELECT o.id, o.name FROM organization_sso_configs c
		 JOIN organizations o ON o.id = c.organization_id
		 JOIN organization_members m ON m.organization_id = o.id
		 WHERE m.user_id = $1 AND c.enforce_sso = true AND m.role != 'owner'
		 LIMIT 1`,
		userID,
	).Scan(&enforcedOrgID, &enforcedOrgName)
	if err == nil {
		httputil.WriteJSON(w, http.StatusForbidden, map[string]any{
			"error":   "sso_required",
			"message": "Your workspace \"" + enforcedOrgName + "\" requires SSO sign-in",
			"orgId":   enforcedOrgID,
			"orgName": enforcedOrgName,
		})
		return
	}

	accessToken, refreshToken, err := h.issueTokens(r.Context(), userID)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to generate tokens")
		return
	}

	h.setRefreshTokenCookie(w, refreshToken)
	httputil.WriteJSON(w, http.StatusOK, tokenResponse{AccessToken: accessToken})
}

func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("refresh_token")
	if err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "refresh token not found")
		return
	}

	claims, err := ValidateToken(h.jwtSecret, cookie.Value)
	if err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid refresh token")
		return
	}

	if claims.TokenType != "refresh" {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid refresh token")
		return
	}

	if claims.TokenID == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid refresh token")
		return
	}

	if err := h.validateStoredRefreshToken(r.Context(), claims.UserID, claims.TokenID); err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid refresh token")
		return
	}

	if err := h.revokeRefreshToken(r.Context(), claims.TokenID); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to revoke refresh token")
		return
	}

	accessToken, refreshToken, err := h.issueTokens(r.Context(), claims.UserID)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to generate tokens")
		return
	}

	h.setRefreshTokenCookie(w, refreshToken)
	httputil.WriteJSON(w, http.StatusOK, tokenResponse{AccessToken: accessToken})
}

func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("refresh_token"); err == nil {
		if claims, err := ValidateToken(h.jwtSecret, cookie.Value); err == nil && claims.TokenType == "refresh" && claims.TokenID != "" {
			_ = h.revokeRefreshToken(r.Context(), claims.TokenID)
		}
	}
	// Clear cookie at both current and legacy paths
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    "",
		Path:     "/api/auth",
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req forgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Email == "" {
		httputil.WriteError(w, http.StatusBadRequest, "email is required")
		return
	}

	response := messageResponse{Message: "If an account with that email exists, we've sent a password reset link"}

	// No email backend → reset link can't be delivered. Skip DB writes (avoid
	// orphan tokens) and return the same generic message to avoid enumeration.
	if h.emailSender == nil || !h.emailSender.HasBackend() {
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	var userID, userName string
	err := h.db.QueryRow(r.Context(),
		"SELECT id, name FROM users WHERE email = $1", req.Email,
	).Scan(&userID, &userName)
	if err != nil {
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL",
		userID,
	); err != nil {
		slog.Error("forgot-password: failed to invalidate old tokens", "error", err)
	}

	rawToken, tokenHash, err := generateSecureToken()
	if err != nil {
		slog.Error("forgot-password: failed to generate token", "error", err)
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ($1, $2, $3)",
		tokenHash, userID, time.Now().Add(resetTokenExpiry),
	); err != nil {
		slog.Error("forgot-password: failed to store token", "error", err)
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	resetLink := h.baseURL + "/reset-password?token=" + rawToken
	if h.emailSender != nil {
		if err := h.emailSender.SendPasswordReset(r.Context(), req.Email, userName, resetLink); err != nil {
			slog.Error("forgot-password: failed to send email", "error", err)
		}
	}

	httputil.WriteJSON(w, http.StatusOK, response)
}

type resetPasswordRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

func (h *Handler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	var req resetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Token == "" || req.Password == "" {
		httputil.WriteError(w, http.StatusBadRequest, "token and password are required")
		return
	}

	if msg := validate.Password(req.Password); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg)
		return
	}

	tokenHash := hashToken(req.Token)

	var userID string
	err := h.db.QueryRow(r.Context(),
		"SELECT user_id FROM password_resets WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()",
		tokenHash,
	).Scan(&userID)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid or expired reset link")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE password_resets SET used_at = now() WHERE token_hash = $1",
		tokenHash,
	); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to process reset")
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE users SET password = $1, updated_at = now() WHERE id = $2",
		string(hashedPassword), userID,
	); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update password")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE refresh_tokens SET revoked = true, revoked_at = now() WHERE user_id = $1 AND revoked = false",
		userID,
	); err != nil {
		slog.Error("reset-password: failed to revoke refresh tokens", "error", err)
	}

	// A reset is account recovery: assume the credentials were compromised and
	// cut off API keys too, which otherwise never expire (SR-05).
	if _, err := h.db.Exec(r.Context(),
		"DELETE FROM api_keys WHERE user_id = $1",
		userID,
	); err != nil {
		slog.Error("reset-password: failed to revoke API keys", "error", err)
	}

	httputil.WriteJSON(w, http.StatusOK, messageResponse{Message: "Password updated successfully"})
}

type confirmEmailRequest struct {
	Token string `json:"token"`
}

func (h *Handler) ConfirmEmail(w http.ResponseWriter, r *http.Request) {
	var req confirmEmailRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Token == "" {
		httputil.WriteError(w, http.StatusBadRequest, "token is required")
		return
	}

	tokenHash := hashToken(req.Token)

	var userID string
	err := h.db.QueryRow(r.Context(),
		"SELECT user_id FROM email_confirmations WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()",
		tokenHash,
	).Scan(&userID)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid or expired confirmation link")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE email_confirmations SET used_at = now() WHERE token_hash = $1",
		tokenHash,
	); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to process confirmation")
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE users SET email_verified = true, updated_at = now() WHERE id = $1",
		userID,
	); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to verify email")
		return
	}

	if h.emailSender != nil {
		var userEmail, userName string
		if err := h.db.QueryRow(r.Context(),
			"SELECT email, name FROM users WHERE id = $1", userID,
		).Scan(&userEmail, &userName); err != nil {
			slog.Error("confirm-email: failed to load user for welcome email", "error", err)
		} else {
			dashboardURL := h.baseURL
			if err := h.emailSender.SendWelcome(r.Context(), userEmail, userName, dashboardURL); err != nil {
				slog.Error("confirm-email: failed to send welcome email", "error", err)
			}
		}
	}

	httputil.WriteJSON(w, http.StatusOK, messageResponse{Message: "Email confirmed successfully. You can now sign in."})
}

type resendConfirmationRequest struct {
	Email string `json:"email"`
}

func (h *Handler) ResendConfirmation(w http.ResponseWriter, r *http.Request) {
	var req resendConfirmationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Email == "" {
		httputil.WriteError(w, http.StatusBadRequest, "email is required")
		return
	}

	if h.emailSender == nil || !h.emailSender.HasBackend() {
		httputil.WriteError(w, http.StatusBadRequest, "email backend not configured")
		return
	}

	response := messageResponse{Message: "If an unverified account with that email exists, we've sent a confirmation link"}

	var userID, userName string
	var emailVerified bool
	err := h.db.QueryRow(r.Context(),
		"SELECT id, name, email_verified FROM users WHERE email = $1", req.Email,
	).Scan(&userID, &userName, &emailVerified)
	if err != nil {
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	if emailVerified {
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"UPDATE email_confirmations SET used_at = now() WHERE user_id = $1 AND used_at IS NULL",
		userID,
	); err != nil {
		slog.Error("resend-confirmation: failed to invalidate old tokens", "error", err)
	}

	rawToken, tokenHash, err := generateSecureToken()
	if err != nil {
		slog.Error("resend-confirmation: failed to generate token", "error", err)
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	if _, err := h.db.Exec(r.Context(),
		"INSERT INTO email_confirmations (token_hash, user_id, expires_at) VALUES ($1, $2, $3)",
		tokenHash, userID, time.Now().Add(confirmTokenExpiry),
	); err != nil {
		slog.Error("resend-confirmation: failed to store token", "error", err)
		httputil.WriteJSON(w, http.StatusOK, response)
		return
	}

	confirmLink := h.baseURL + "/confirm-email?token=" + rawToken
	if h.emailSender != nil {
		if err := h.emailSender.SendConfirmation(r.Context(), req.Email, userName, confirmLink); err != nil {
			slog.Error("resend-confirmation: failed to send email", "error", err)
		}
	}

	httputil.WriteJSON(w, http.StatusOK, response)
}

type userResponse struct {
	ID                      string `json:"id"`
	AutoTranscribeRevision  int64  `json:"autoTranscribeRevision"`
	AutoTranscribeNewVideos bool   `json:"autoTranscribeNewVideos"`
	Name                    string `json:"name"`
	Email                   string `json:"email"`
	TranscriptionLanguage   string `json:"transcriptionLanguage"`
	NoiseReduction          bool   `json:"noiseReduction"`
	RetentionDays           int    `json:"retentionDays"`
}

func (h *Handler) GetUser(w http.ResponseWriter, r *http.Request) {
	userID := UserIDFromContext(r.Context())

	resp := userResponse{ID: userID}
	err := h.db.QueryRow(r.Context(),
		"SELECT name, email, transcription_language, noise_reduction, retention_days, auto_transcribe, auto_transcribe_revision FROM users WHERE id = $1", userID,
	).Scan(&resp.Name, &resp.Email, &resp.TranscriptionLanguage, &resp.NoiseReduction, &resp.RetentionDays, &resp.AutoTranscribeNewVideos, &resp.AutoTranscribeRevision)
	if err != nil {
		httputil.WriteError(w, http.StatusNotFound, "user not found")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, resp)
}

type updateUserRequest struct {
	AutoTranscribeNewVideos *bool  `json:"autoTranscribeNewVideos"`
	Name                    string `json:"name"`
	CurrentPassword         string `json:"currentPassword"`
	NewPassword             string `json:"newPassword"`
	TranscriptionLanguage   string `json:"transcriptionLanguage"`
	NoiseReduction          *bool  `json:"noiseReduction"`
	RetentionDays           *int   `json:"retentionDays"`
}

// A separate route prevents older servers from silently accepting a conditional save as unconditional.
func (h *Handler) UpdateTranscriptionPreference(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID   string `json:"userId"`
		Revision *int64 `json:"autoTranscribeRevision"`
		Enabled  *bool  `json:"autoTranscribeNewVideos"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" || req.Revision == nil || *req.Revision < 0 || req.Enabled == nil {
		httputil.WriteError(w, http.StatusBadRequest, "a user ID, revision and transcription preference are required")
		return
	}
	if req.UserID != UserIDFromContext(r.Context()) {
		httputil.WriteError(w, http.StatusForbidden, "the signed-in account has changed")
		return
	}
	var revision int64
	err := h.db.QueryRow(r.Context(),
		`UPDATE users SET auto_transcribe=$1, auto_transcribe_revision=auto_transcribe_revision+1, updated_at=now()
		 WHERE id=$2 AND auto_transcribe_revision=$3 RETURNING auto_transcribe_revision`,
		*req.Enabled, req.UserID, *req.Revision,
	).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusConflict, "the transcription preference has changed")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to save transcription preference")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"autoTranscribeRevision": revision, "autoTranscribeNewVideos": *req.Enabled})
}

func (h *Handler) UpdateUser(w http.ResponseWriter, r *http.Request) {
	var req updateUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	userID := UserIDFromContext(r.Context())
	hasNameChange := req.Name != ""
	hasPasswordChange := req.NewPassword != ""
	hasLanguageChange := req.TranscriptionLanguage != ""
	hasNoiseReductionChange := req.NoiseReduction != nil
	hasRetentionChange := req.RetentionDays != nil

	if !hasNameChange && !hasPasswordChange && !hasLanguageChange && !hasNoiseReductionChange && !hasRetentionChange && req.AutoTranscribeNewVideos == nil {
		httputil.WriteError(w, http.StatusBadRequest, "nothing to update")
		return
	}

	if hasLanguageChange {
		if !languages.IsValidTranscriptionLanguage(req.TranscriptionLanguage) {
			httputil.WriteError(w, http.StatusBadRequest, "invalid transcription language")
			return
		}
		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET transcription_language = $1, updated_at = now() WHERE id = $2",
			req.TranscriptionLanguage, userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update transcription language")
			return
		}
	}

	if hasNoiseReductionChange {
		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET noise_reduction = $1, updated_at = now() WHERE id = $2",
			*req.NoiseReduction, userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update noise reduction")
			return
		}
	}

	if hasRetentionChange {
		if msg := validate.RetentionDays(*req.RetentionDays); msg != "" {
			httputil.WriteError(w, http.StatusBadRequest, msg)
			return
		}
		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET retention_days = $1, updated_at = now() WHERE id = $2",
			*req.RetentionDays, userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update retention days")
			return
		}
	}

	if hasPasswordChange {
		if req.CurrentPassword == "" {
			httputil.WriteError(w, http.StatusBadRequest, "current password is required to set a new password")
			return
		}

		if msg := validate.Password(req.NewPassword); msg != "" {
			httputil.WriteError(w, http.StatusBadRequest, msg)
			return
		}

		var currentHash string
		err := h.db.QueryRow(r.Context(),
			"SELECT password FROM users WHERE id = $1", userID,
		).Scan(&currentHash)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to verify password")
			return
		}

		if err := bcrypt.CompareHashAndPassword([]byte(currentHash), []byte(req.CurrentPassword)); err != nil {
			httputil.WriteError(w, http.StatusUnauthorized, "current password is incorrect")
			return
		}

		newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to hash password")
			return
		}

		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET password = $1, updated_at = now() WHERE id = $2",
			string(newHash), userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update password")
			return
		}

		// Changing the password is what a user does after suspecting theft, so
		// it must invalidate stolen sessions here too — not just on the reset
		// flow (SR-04). The caller re-authenticates with their new password.
		if _, err := h.db.Exec(r.Context(),
			"UPDATE refresh_tokens SET revoked = true, revoked_at = now() WHERE user_id = $1 AND revoked = false",
			userID,
		); err != nil {
			slog.Error("update-user: failed to revoke refresh tokens", "error", err)
		}

		// Same reasoning as the reset flow: a password change is a lock-out
		// action, so cut off never-expiring API keys too (SR-05).
		if _, err := h.db.Exec(r.Context(),
			"DELETE FROM api_keys WHERE user_id = $1",
			userID,
		); err != nil {
			slog.Error("update-user: failed to revoke API keys", "error", err)
		}
	}

	if hasNameChange {
		if msg := validate.Name(req.Name); msg != "" {
			httputil.WriteError(w, http.StatusBadRequest, msg)
			return
		}

		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET name = $1, updated_at = now() WHERE id = $2",
			req.Name, userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update name")
			return
		}
	}

	if req.AutoTranscribeNewVideos != nil {
		if _, err := h.db.Exec(r.Context(),
			"UPDATE users SET auto_transcribe = $1, updated_at = now() WHERE id = $2",
			*req.AutoTranscribeNewVideos, userID,
		); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "failed to update automatic transcription")
			return
		}
	}

	httputil.WriteJSON(w, http.StatusOK, messageResponse{Message: "Settings updated"})
}

func (h *Handler) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "authorization header required")
			return
		}

		tokenStr, found := strings.CutPrefix(authHeader, "Bearer ")
		if !found {
			httputil.WriteError(w, http.StatusUnauthorized, "invalid authorization header format")
			return
		}

		claims, err := ValidateToken(h.jwtSecret, tokenStr)
		if err != nil {
			httputil.WriteError(w, http.StatusUnauthorized, "invalid token")
			return
		}

		if claims.TokenType != "access" {
			httputil.WriteError(w, http.StatusUnauthorized, "invalid token type")
			return
		}

		ctx := context.WithValue(r.Context(), userIDKey, claims.UserID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func UserIDFromContext(ctx context.Context) string {
	userID, _ := ctx.Value(userIDKey).(string)
	return userID
}

func ContextWithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userIDKey, userID)
}

func OrgIDFromContext(ctx context.Context) string {
	orgID, _ := ctx.Value(orgIDKey).(string)
	return orgID
}

func OrgRoleFromContext(ctx context.Context) string {
	role, _ := ctx.Value(orgRoleKey).(string)
	return role
}

func ContextWithOrg(ctx context.Context, orgID, role string) context.Context {
	ctx = context.WithValue(ctx, orgIDKey, orgID)
	ctx = context.WithValue(ctx, orgRoleKey, role)
	return ctx
}

// SetRefreshTokenCookie sets the refresh token as an HTTP-only cookie at the
// root path. It also clears the legacy cookie at /api/auth to prevent
// duplicate cookies from older client sessions.
func SetRefreshTokenCookie(w http.ResponseWriter, token string, secureCookies bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    "",
		Path:     "/api/auth",
		HttpOnly: true,
		Secure:   secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(RefreshTokenDuration / time.Second),
	})
}

func (h *Handler) setRefreshTokenCookie(w http.ResponseWriter, token string) {
	SetRefreshTokenCookie(w, token, h.secureCookies)
}

// IssueTokens generates an access/refresh token pair for the given user,
// persists the refresh token in the database, and returns both tokens.
func IssueTokens(ctx context.Context, db database.DBTX, jwtSecret, userID string) (accessToken, refreshToken string, err error) {
	tokenID, err := NewTokenID()
	if err != nil {
		return "", "", fmt.Errorf("generate token id: %w", err)
	}

	expiresAt := time.Now().Add(RefreshTokenDuration)
	if _, err := db.Exec(ctx, "INSERT INTO refresh_tokens (token_id, user_id, expires_at, revoked) VALUES ($1, $2, $3, false)", tokenID, userID, expiresAt); err != nil {
		return "", "", fmt.Errorf("store refresh token: %w", err)
	}

	accessToken, err = GenerateAccessToken(jwtSecret, userID)
	if err != nil {
		return "", "", fmt.Errorf("generate access token: %w", err)
	}

	refreshToken, err = GenerateRefreshToken(jwtSecret, userID, tokenID)
	if err != nil {
		return "", "", fmt.Errorf("generate refresh token: %w", err)
	}

	return accessToken, refreshToken, nil
}

func (h *Handler) issueTokens(ctx context.Context, userID string) (accessToken, refreshToken string, err error) {
	return IssueTokens(ctx, h.db, h.jwtSecret, userID)
}

func (h *Handler) validateStoredRefreshToken(ctx context.Context, userID, tokenID string) error {
	var revoked bool
	var expiresAt time.Time
	err := h.db.QueryRow(ctx, "SELECT revoked, expires_at FROM refresh_tokens WHERE token_id = $1 AND user_id = $2", tokenID, userID).Scan(&revoked, &expiresAt)
	if err != nil {
		return err
	}
	if revoked || time.Now().After(expiresAt) {
		return errors.New("token revoked or expired")
	}
	return nil
}

func (h *Handler) revokeRefreshToken(ctx context.Context, tokenID string) error {
	_, err := h.db.Exec(ctx, "UPDATE refresh_tokens SET revoked = true, revoked_at = now() WHERE token_id = $1", tokenID)
	return err
}

// NewTokenID generates a random 16-byte hex-encoded token identifier.
func NewTokenID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
