package video

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sendrec/sendrec/internal/auth"
	"github.com/sendrec/sendrec/internal/webhook"
)

// The JSONB encoding and the keep-when-absent COALESCE only show up against a
// real column; the mocked tests cannot see either.
func TestWebhookHeaders_SurviveSavesThatOmitThem(t *testing.T) {
	pool := accountDB(t)
	userID := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'U') RETURNING id`, uniqueName(t)+"@example.com")
	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testJWTSecret, false)
	client := webhook.New(pool)

	put := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/settings/notifications", bytes.NewBufferString(body))
		req = req.WithContext(auth.ContextWithUserID(req.Context(), userID))
		rec := httptest.NewRecorder()
		h.PutNotificationPreferences(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("PUT %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	headers := func() map[string]string {
		t.Helper()
		cfg, err := client.LookupConfigByUserID(context.Background(), userID)
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		return cfg.Headers
	}

	put(`{"notificationMode":"off","webhookUrl":"https://example.com/hook","webhookHeaders":{"Authorization":"Bearer t"}}`)
	if got := headers()["Authorization"]; got != "Bearer t" {
		t.Fatalf("after save: Authorization = %q", got)
	}

	put(`{"notificationMode":"views_only","webhookUrl":"https://example.com/hook"}`)
	if got := headers()["Authorization"]; got != "Bearer t" {
		t.Fatalf("after save without headers: Authorization = %q, want kept", got)
	}

	put(`{"notificationMode":"off","webhookUrl":"https://example.com/hook","webhookHeaders":{}}`)
	if got := headers(); len(got) != 0 {
		t.Fatalf("after clearing: headers = %v, want none", got)
	}
}

// Settings saves the notification mode, the Slack URL and the webhook from
// separate forms, each sending only its own fields.
func TestNotificationSave_KeepsFieldsItOmits(t *testing.T) {
	pool := accountDB(t)
	userID := mustID(t, pool, `INSERT INTO users (email, password, name) VALUES ($1, 'x', 'U') RETURNING id`, uniqueName(t)+"@example.com")
	h := NewHandler(pool, &mockStorage{}, testBaseURL, 0, 0, 0, 0, testJWTSecret, false)

	put := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/settings/notifications", bytes.NewBufferString(body))
		req = req.WithContext(auth.ContextWithUserID(req.Context(), userID))
		rec := httptest.NewRecorder()
		h.PutNotificationPreferences(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("PUT %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	urls := func() (slackURL, webhookURL *string) {
		t.Helper()
		if err := pool.QueryRow(context.Background(),
			`SELECT slack_webhook_url, webhook_url FROM notification_preferences WHERE user_id = $1`, userID,
		).Scan(&slackURL, &webhookURL); err != nil {
			t.Fatalf("select: %v", err)
		}
		return slackURL, webhookURL
	}

	put(`{"notificationMode":"off","slackWebhookUrl":"https://hooks.slack.com/services/T/B/x","webhookUrl":"https://example.com/hook"}`)

	put(`{"notificationMode":"views_only"}`)
	if s, w := urls(); s == nil || w == nil {
		t.Fatalf("mode change cleared URLs: slack=%v webhook=%v", s, w)
	}

	put(`{"webhookUrl":"https://example.com/other"}`)
	var mode string
	if err := pool.QueryRow(context.Background(), `SELECT view_notification FROM notification_preferences WHERE user_id = $1`, userID).Scan(&mode); err != nil {
		t.Fatalf("select mode: %v", err)
	}
	if mode != "views_only" {
		t.Fatalf("webhook-only save changed mode to %q", mode)
	}

	put(`{"notificationMode":"views_only","slackWebhookUrl":""}`)
	if s, w := urls(); s != nil || w == nil {
		t.Fatalf("clearing Slack: slack=%v webhook=%v, want slack cleared only", s, w)
	}

	put(`{"notificationMode":"views_only","webhookUrl":""}`)
	if _, w := urls(); w != nil {
		t.Fatalf("clearing webhook: webhook=%v, want cleared", *w)
	}
}
