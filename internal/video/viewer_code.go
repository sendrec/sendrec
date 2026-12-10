package video

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/sendrec/sendrec/internal/httputil"
	"github.com/sendrec/sendrec/internal/validate"
)

const (
	maxCodeAttempts = 5
	// Caps how many different addresses one link mails per day, so a share
	// link can't be used to spray codes at a list of strangers.
	maxCodeAddressesPerLinkPerDay = 100
	verifiedGateCookieTTL         = 7 * 24 * time.Hour
)

var viewerCodePattern = regexp.MustCompile(`^[0-9]{6}$`)

// One row per link and address. A new code resets the guesses; the send
// count only resets once its hour is over, and at most 3 codes go out per hour.
const issueViewerCodeSQL = `INSERT INTO viewer_email_codes (share_token, email, code_hash, expires_at)
 VALUES ($1, $2, $3, now() + interval '10 minutes')
 ON CONFLICT (share_token, email) DO UPDATE SET
     code_hash = EXCLUDED.code_hash,
     attempts = 0,
     expires_at = EXCLUDED.expires_at,
     sends = CASE WHEN viewer_email_codes.window_started_at < now() - interval '1 hour' THEN 1 ELSE viewer_email_codes.sends + 1 END,
     window_started_at = CASE WHEN viewer_email_codes.window_started_at < now() - interval '1 hour' THEN now() ELSE viewer_email_codes.window_started_at END
 WHERE viewer_email_codes.window_started_at < now() - interval '1 hour' OR viewer_email_codes.sends < 3
 RETURNING sends`

// Counting the guess in the same statement that reads the code keeps
// parallel guesses from getting past the limit.
var guessViewerCodeSQL = fmt.Sprintf(`UPDATE viewer_email_codes SET attempts = attempts + 1
 WHERE share_token = $1 AND email = $2 AND expires_at > now() AND attempts < %d
 RETURNING code_hash, attempts`, maxCodeAttempts)

// A used code gets an expiry no clock can be before: now() is fixed when a
// transaction starts, so a parallel confirm that began earlier would still
// see a code expired "now" as live.
const useViewerCodeSQL = `UPDATE viewer_email_codes SET expires_at = '-infinity'
 WHERE share_token = $1 AND email = $2 AND code_hash = $3 AND expires_at > now()`

// shareVerificationSQL resolves the workspace setting for a video or playlist
// link: the organization's when it has one, otherwise the owner's.
const shareVerificationSQL = `SELECT COALESCE(
     (SELECT COALESCE(o.verify_viewer_emails, u.verify_viewer_emails) FROM videos v
      JOIN users u ON u.id = v.user_id LEFT JOIN organizations o ON o.id = v.organization_id
      WHERE v.share_token = $1 LIMIT 1),
     (SELECT COALESCE(o.verify_viewer_emails, u.verify_viewer_emails) FROM playlists p
      JOIN users u ON u.id = p.user_id LEFT JOIN organizations o ON o.id = p.organization_id
      WHERE p.share_token = $1 LIMIT 1),
     false)`

func newViewerCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func viewerCodeHash(hmacSecret, shareToken, emailKey, code string) string {
	mac := hmac.New(sha256.New, deriveCookieKey(hmacSecret, "viewer-code"))
	mac.Write([]byte(shareToken + "|" + emailKey + "|" + code))
	return hex.EncodeToString(mac.Sum(nil))
}

// signVerifiedEmailGateCookie signs "email|expiry" under its own key, so a
// cookie issued without a code can never pass for one issued with one.
func signVerifiedEmailGateCookie(hmacSecret, shareToken, email string, expires time.Time) string {
	payload := email + "|" + strconv.FormatInt(expires.Unix(), 10)
	mac := hmac.New(sha256.New, deriveCookieKey(hmacSecret, "email-gate-verified-cookie"))
	mac.Write([]byte(shareToken + "|" + payload))
	return payload + "|" + hex.EncodeToString(mac.Sum(nil))
}

func verifyVerifiedEmailGateCookie(hmacSecret, shareToken, value string, now time.Time) (string, bool) {
	// The signature and expiry hold no "|", so split from the right; the address may contain one.
	i := strings.LastIndexByte(value, '|')
	if i < 0 {
		return "", false
	}
	j := strings.LastIndexByte(value[:i], '|')
	if j < 0 {
		return "", false
	}
	expires, err := strconv.ParseInt(value[j+1:i], 10, 64)
	if err != nil {
		return "", false
	}
	email := value[:j]
	expected := signVerifiedEmailGateCookie(hmacSecret, shareToken, email, time.Unix(expires, 0))
	if !hmac.Equal([]byte(expected), []byte(value)) || now.Unix() >= expires {
		return "", false
	}
	return email, true
}

// emailGateAccess reports whether the request carries a gate cookie that lets
// it past this link's email gate. A cookie issued without a code only counts
// while the link's workspace doesn't require verification; if that can't be
// checked, access is refused.
func (h *Handler) emailGateAccess(r *http.Request, shareToken string) (string, bool) {
	cookie, err := r.Cookie(emailGateCookieName(shareToken))
	if err != nil {
		return "", false
	}
	if email, ok := verifyVerifiedEmailGateCookie(h.hmacSecret, shareToken, cookie.Value, time.Now()); ok {
		return email, true
	}
	email, ok := verifyEmailGateCookie(h.hmacSecret, shareToken, cookie.Value)
	if !ok {
		return "", false
	}
	var required bool
	if err := h.db.QueryRow(r.Context(), shareVerificationSQL, shareToken).Scan(&required); err != nil {
		slog.Error("email-gate: failed to read viewer verification setting", "error", err)
		return "", false
	}
	if required {
		return "", false
	}
	return email, true
}

func (h *Handler) hasVerifiedGateCookie(r *http.Request, shareToken string) bool {
	cookie, err := r.Cookie(emailGateCookieName(shareToken))
	if err != nil {
		return false
	}
	_, ok := verifyVerifiedEmailGateCookie(h.hmacSecret, shareToken, cookie.Value, time.Now())
	return ok
}

func isJSONRequest(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// issueViewerCode stores a fresh code for the address and emails it. A plain
// form post from another site can't trigger it: those can't send JSON.
func (h *Handler) issueViewerCode(w http.ResponseWriter, r *http.Request, shareToken, email string) {
	if !isJSONRequest(r) {
		httputil.WriteError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return
	}
	ctx := r.Context()
	key := strings.ToLower(email)

	code, err := newViewerCode()
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return
	}
	if !h.reserveViewerCode(ctx, w, shareToken, key, viewerCodeHash(h.hmacSecret, shareToken, key, code)) {
		return
	}

	if !h.emailDomainAccepted(w, r, email) {
		return
	}
	if h.viewerCodeSender == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "couldn't send the code, try again")
		return
	}
	if err := h.viewerCodeSender.SendViewerCode(ctx, email, code); err != nil {
		slog.Error("email-gate: failed to send viewer code", "error", err)
		httputil.WriteError(w, http.StatusServiceUnavailable, "couldn't send the code, try again")
		return
	}
	httputil.WriteJSON(w, http.StatusAccepted, map[string]bool{"verificationRequired": true})
}

// reserveViewerCode stores the code if both send limits allow it. It writes
// the error response and returns false when they don't. The daily cap is a
// count followed by an insert, so sends for one link take a lock first;
// otherwise parallel requests would all see room under the cap.
func (h *Handler) reserveViewerCode(ctx context.Context, w http.ResponseWriter, shareToken, key, hash string) bool {
	pool, ok := h.db.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "viewer-code:"+shareToken); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	var others int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM viewer_email_codes
		 WHERE share_token = $1 AND email <> $2 AND window_started_at > now() - interval '24 hours'`,
		shareToken, key,
	).Scan(&others); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	if others >= maxCodeAddressesPerLinkPerDay {
		httputil.WriteError(w, http.StatusTooManyRequests, "this link has sent too many codes today, try again tomorrow")
		return false
	}
	var sends int
	err = tx.QueryRow(ctx, issueViewerCodeSQL, shareToken, key, hash).Scan(&sends)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusTooManyRequests, "too many codes sent to this address, try again in an hour")
		return false
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't send the code, try again")
		return false
	}
	return true
}

// consumeViewerCode checks a code and uses it up. It writes the error
// response and returns false when the code doesn't let the viewer in.
func (h *Handler) consumeViewerCode(w http.ResponseWriter, r *http.Request, shareToken, email, code string) bool {
	ctx := r.Context()
	key := strings.ToLower(email)

	var hash string
	var attempts int
	err := h.db.QueryRow(ctx, guessViewerCodeSQL, shareToken, key).Scan(&hash, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusBadRequest, "this code has expired, request a new one")
		return false
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't check the code, try again")
		return false
	}
	if !hmac.Equal([]byte(hash), []byte(viewerCodeHash(h.hmacSecret, shareToken, key, code))) {
		if attempts >= maxCodeAttempts {
			httputil.WriteError(w, http.StatusBadRequest, "too many tries, request a new code")
		} else {
			httputil.WriteError(w, http.StatusBadRequest, "that code isn't right")
		}
		return false
	}

	// Only one request can use a code, even if two arrive together.
	tag, err := h.db.Exec(ctx, useViewerCodeSQL, shareToken, key, hash)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't check the code, try again")
		return false
	}
	if tag.RowsAffected() != 1 {
		httputil.WriteError(w, http.StatusBadRequest, "this code has expired, request a new one")
		return false
	}
	return true
}

func setVerifiedEmailGateCookie(w http.ResponseWriter, hmacSecret, shareToken, email string, secure bool) {
	value := signVerifiedEmailGateCookie(hmacSecret, shareToken, email, time.Now().Add(verifiedGateCookieTTL))
	setEmailGateCookie(w, shareToken, value, secure)
}

type gateVideo struct {
	id        string
	gate      bool
	password  *string
	expiresAt *time.Time
	verify    bool
}

func (h *Handler) lookupGateVideo(ctx context.Context, shareToken string) (gateVideo, error) {
	var v gateVideo
	err := h.db.QueryRow(ctx,
		`SELECT v.id, v.email_gate_enabled, v.share_password, v.share_expires_at,
		        COALESCE(o.verify_viewer_emails, u.verify_viewer_emails)
		 FROM videos v
		 JOIN users u ON u.id = v.user_id
		 LEFT JOIN organizations o ON o.id = v.organization_id
		 WHERE v.share_token = $1 AND v.status IN ('ready', 'processing')`,
		shareToken,
	).Scan(&v.id, &v.gate, &v.password, &v.expiresAt, &v.verify)
	return v, err
}

// codeGateOpen reports whether this request may ask for or use a code: the
// video is email-gated, its link is live, and any share password was entered.
func (h *Handler) codeGateOpen(r *http.Request, shareToken string, v gateVideo) bool {
	if !v.gate || (v.expiresAt != nil && !v.expiresAt.After(time.Now())) {
		return false
	}
	return v.password == nil || hasValidWatchCookie(r, h.hmacSecret, shareToken, *v.password)
}

type confirmViewerRequest struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

// decodeConfirmRequest reads and checks a code confirmation. It writes the
// error response and returns false when the request is unusable.
func decodeConfirmRequest(w http.ResponseWriter, r *http.Request) (confirmViewerRequest, bool) {
	var req confirmViewerRequest
	if !isJSONRequest(r) {
		httputil.WriteError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return req, false
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body")
		return req, false
	}
	req.Email = strings.TrimSpace(req.Email)
	req.Code = strings.TrimSpace(req.Code)
	if msg := validate.Email(req.Email); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg)
		return req, false
	}
	if !viewerCodePattern.MatchString(req.Code) {
		httputil.WriteError(w, http.StatusBadRequest, "enter the 6-digit code from the email")
		return req, false
	}
	return req, true
}

func (h *Handler) ConfirmViewer(w http.ResponseWriter, r *http.Request) {
	shareToken := chi.URLParam(r, "shareToken")
	req, ok := decodeConfirmRequest(w, r)
	if !ok {
		return
	}

	v, err := h.lookupGateVideo(r.Context(), shareToken)
	if err != nil || !h.codeGateOpen(r, shareToken, v) {
		httputil.WriteError(w, http.StatusNotFound, "video not found")
		return
	}
	if !h.consumeViewerCode(w, r, shareToken, req.Email, req.Code) {
		return
	}

	// A verified confirm also moves an older, unverified row for this address
	// to this browser, so its views are attributed to the verified viewer.
	if _, err := h.db.Exec(r.Context(),
		`INSERT INTO video_viewers (video_id, email, viewer_hash) VALUES ($1, $2, $3)
		 ON CONFLICT (video_id, email) DO UPDATE SET viewer_hash = EXCLUDED.viewer_hash`,
		v.id, req.Email, viewerHash(httputil.ClientIP(r), r.UserAgent()),
	); err != nil {
		slog.Error("email-gate: failed to record verified viewer", "video_id", v.id, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "couldn't record your visit, request a new code")
		return
	}

	setVerifiedEmailGateCookie(w, h.hmacSecret, shareToken, req.Email, h.secureCookies)
	w.WriteHeader(http.StatusOK)
}

// emailGateCodeForm is the second step of every email gate page, shown once
// the server answers 202 with a code on its way.
const emailGateCodeForm = `
        <form id="code-form" hidden>
            <input class="gate-input" type="text" id="code-input" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" placeholder="6-digit code" aria-label="6-digit code" required>
            <button type="submit" id="code-btn">Confirm</button>
        </form>
        <button type="button" id="resend-btn" class="gate-resend" hidden>Send a new code</button>`

// emailGateScript drives both gate steps. identifyPath is a template string,
// so it may contain {{.ShareToken}}.
func emailGateScript(identifyPath string) string {
	return `
        (function() {
            var identifyURL = '` + identifyPath + `';
            var form = document.getElementById('email-gate-form');
            var btn = document.getElementById('submit-btn');
            var codeForm = document.getElementById('code-form');
            var codeInput = document.getElementById('code-input');
            var codeBtn = document.getElementById('code-btn');
            var resendBtn = document.getElementById('resend-btn');
            var prompt = document.getElementById('gate-prompt');
            var errEl = document.getElementById('error-msg');
            var email = '';
            function showError(msg) { errEl.textContent = msg || 'Something went wrong'; errEl.style.display = 'block'; }
            function hideError() { errEl.style.display = 'none'; }
            function post(url, body) {
                return fetch(url, {
                    method: 'POST',
                    headers: {'Content-Type': 'application/json'},
                    body: JSON.stringify(body)
                }).then(function(r) {
                    return r.json().catch(function() { return {}; }).then(function(d) { return {status: r.status, ok: r.ok, data: d}; });
                });
            }
            function requestCode(button) {
                button.disabled = true;
                hideError();
                post(identifyURL, {email: email}).then(function(res) {
                    button.disabled = false;
                    if (res.status === 202) {
                        form.hidden = true;
                        codeForm.hidden = false;
                        resendBtn.hidden = false;
                        if (prompt) { prompt.textContent = 'We emailed a 6-digit code to ' + email + '. Enter it to watch.'; }
                        codeInput.value = '';
                        codeInput.focus();
                    } else if (res.ok) {
                        window.location.reload();
                    } else {
                        showError(res.data.error);
                    }
                }).catch(function() { button.disabled = false; showError(); });
            }
            form.addEventListener('submit', function(e) {
                e.preventDefault();
                email = document.getElementById('email-input').value.trim();
                requestCode(btn);
            });
            resendBtn.addEventListener('click', function() { requestCode(resendBtn); });
            codeForm.addEventListener('submit', function(e) {
                e.preventDefault();
                codeBtn.disabled = true;
                hideError();
                post(identifyURL + '/confirm', {email: email, code: codeInput.value.trim()}).then(function(res) {
                    if (res.ok) { window.location.reload(); return; }
                    codeBtn.disabled = false;
                    showError(res.data.error);
                }).catch(function() { codeBtn.disabled = false; showError(); });
            });
        })();
    `
}
