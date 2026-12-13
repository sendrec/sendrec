package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sendrec/sendrec/internal/database"
)

const maxResponseBodyBytes = 1024

const (
	MaxHeaders           = 10
	MaxHeaderNameLength  = 100
	MaxHeaderValueLength = 2000
)

// headerName is an RFC 9110 token; anything else would be rejected by the
// HTTP client at send time, so it is refused at save time instead.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// reservedHeaders are set by the client or transport. Letting a user override
// them would break signing, framing or routing of the request.
var reservedHeaders = map[string]bool{
	"Host":                true,
	"Content-Type":        true,
	"Content-Length":      true,
	"Transfer-Encoding":   true,
	"Connection":          true,
	"Te":                  true,
	"Upgrade":             true,
	"Trailer":             true,
	"Keep-Alive":          true,
	"X-Webhook-Signature": true,
}

// Config is where and how a user's events are delivered.
type Config struct {
	URL     string
	Secret  string
	Headers map[string]string
}

// ValidateHeaders returns a user-facing error message, or "" when headers are
// safe to send with every delivery.
func ValidateHeaders(headers map[string]string) string {
	if len(headers) > MaxHeaders {
		return fmt.Sprintf("at most %d custom headers are allowed", MaxHeaders)
	}
	for name, value := range headers {
		if len(name) > MaxHeaderNameLength || !headerName.MatchString(name) {
			return fmt.Sprintf("invalid header name %q", name)
		}
		if reservedHeaders[http.CanonicalHeaderKey(name)] {
			return fmt.Sprintf("header %q is set by SendRec and cannot be overridden", name)
		}
		if len(value) > MaxHeaderValueLength {
			return fmt.Sprintf("header %q value must be %d characters or fewer", name, MaxHeaderValueLength)
		}
		if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) {
			return fmt.Sprintf("header %q value contains invalid characters", name)
		}
	}
	return ""
}

// Event represents a webhook event to dispatch.
type Event struct {
	Name      string         `json:"event"`
	Timestamp time.Time      `json:"timestamp"`
	Data      map[string]any `json:"data"`
}

// Client dispatches webhook events with retries and delivery logging.
type Client struct {
	db          database.DBTX
	http        *http.Client
	retryDelays []time.Duration
}

// New creates a webhook client.
//
// The transport refuses to dial internal addresses and does not follow
// redirects: both are ways a user-supplied URL can reach services that are not
// on the internet (SR-06).
func New(db database.DBTX) *Client {
	return &Client{
		db: db,
		http: &http.Client{
			Timeout:   10 * time.Second,
			Transport: NewSafeTransport(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		retryDelays: []time.Duration{1 * time.Second, 4 * time.Second},
	}
}

// SignPayload computes HMAC-SHA256 of the payload using the secret.
func SignPayload(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Dispatch sends an event to the webhook URL with up to 3 attempts.
// Each attempt is logged to webhook_deliveries.
func (c *Client) Dispatch(ctx context.Context, userID string, cfg Config, event Event) error {
	body, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}

	signature := SignPayload(cfg.Secret, body)
	maxAttempts := 1 + len(c.retryDelays)
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		statusCode, respBody, err := c.doPost(ctx, cfg, body, signature)
		c.logDelivery(ctx, userID, event.Name, body, statusCode, respBody, attempt)

		if err == nil && statusCode != nil && *statusCode >= 200 && *statusCode < 300 {
			return nil
		}

		if err != nil {
			lastErr = err
		} else if statusCode != nil {
			lastErr = fmt.Errorf("webhook returned status %d", *statusCode)
		}

		if attempt < maxAttempts {
			select {
			case <-time.After(c.retryDelays[attempt-1]):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	return lastErr
}

func (c *Client) doPost(ctx context.Context, cfg Config, body []byte, signature string) (*int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("create webhook request: %w", err)
	}
	for name, value := range cfg.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Webhook-Signature", signature)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err.Error(), err
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseBodyBytes)+1))
	respBody := string(respBytes)
	if len(respBody) > maxResponseBodyBytes {
		respBody = respBody[:maxResponseBodyBytes]
	}

	return &resp.StatusCode, respBody, nil
}

func (c *Client) logDelivery(ctx context.Context, userID, event string, payload []byte, statusCode *int, responseBody string, attempt int) {
	if _, err := c.db.Exec(ctx,
		`INSERT INTO webhook_deliveries (user_id, event, payload, status_code, response_body, attempt)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		userID, event, payload, statusCode, responseBody, attempt,
	); err != nil {
		slog.Error("webhook: failed to log delivery", "user_id", userID, "error", err)
	}
}

// LookupConfigByUserID fetches the webhook delivery config for a user by ID.
func (c *Client) LookupConfigByUserID(ctx context.Context, userID string) (Config, error) {
	var url, sec *string
	var headers map[string]string
	err := c.db.QueryRow(ctx,
		`SELECT webhook_url, webhook_secret, webhook_headers
		 FROM notification_preferences
		 WHERE user_id = $1 AND webhook_url IS NOT NULL`,
		userID,
	).Scan(&url, &sec, &headers)
	if err != nil {
		return Config{}, err
	}
	if url == nil || sec == nil {
		return Config{}, fmt.Errorf("no webhook configured")
	}
	return Config{URL: *url, Secret: *sec, Headers: headers}, nil
}
