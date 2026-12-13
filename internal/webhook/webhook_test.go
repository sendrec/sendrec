package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v6"
)

func TestSignPayload(t *testing.T) {
	secret := "test-secret"
	payload := []byte(`{"event":"video.viewed","data":{}}`)

	signature := SignPayload(secret, payload)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if signature != expected {
		t.Errorf("expected signature %s, got %s", expected, signature)
	}

	if !strings.HasPrefix(signature, "sha256=") {
		t.Errorf("signature should start with sha256= prefix, got %s", signature)
	}
}

func TestSignPayloadDifferentSecrets(t *testing.T) {
	payload := []byte(`{"event":"video.viewed"}`)

	sig1 := SignPayload("secret-one", payload)
	sig2 := SignPayload("secret-two", payload)

	if sig1 == sig2 {
		t.Errorf("different secrets should produce different signatures, both got %s", sig1)
	}
}

func expectDeliveryLog(mock pgxmock.PgxPoolIface, eventName string, attempt int) {
	mock.ExpectExec("INSERT INTO webhook_deliveries").
		WithArgs(pgxmock.AnyArg(), eventName, pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), attempt).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
}

// allowLocalDispatch lets a test dial the httptest server on loopback, which the
// SSRF guard blocks by default (SR-06).
func allowLocalDispatch(t *testing.T) {
	t.Helper()
	previous := AllowPrivateTargets
	AllowPrivateTargets = true
	t.Cleanup(func() { AllowPrivateTargets = previous })
}

func TestDispatchSuccess(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	var receivedSignature string
	var receivedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedSignature = r.Header.Get("X-Webhook-Signature")
		receivedBody = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(receivedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	event := Event{
		Name:      "video.viewed",
		Timestamp: time.Date(2026, 2, 21, 12, 0, 0, 0, time.UTC),
		Data:      map[string]any{"videoId": "abc123"},
	}

	eventJSON, _ := json.Marshal(event)
	expectedSignature := SignPayload("my-secret", eventJSON)

	expectDeliveryLog(mock, "video.viewed", 1)

	client := New(mock)
	client.retryDelays = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}

	err = client.Dispatch(context.Background(), "user-1", Config{URL: server.URL, Secret: "my-secret"}, event)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if receivedSignature != expectedSignature {
		t.Errorf("expected signature %s, got %s", expectedSignature, receivedSignature)
	}

	var receivedEvent Event
	if err := json.Unmarshal(receivedBody, &receivedEvent); err != nil {
		t.Fatalf("failed to unmarshal received body: %v", err)
	}
	if receivedEvent.Name != "video.viewed" {
		t.Errorf("expected event name video.viewed, got %s", receivedEvent.Name)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet mock expectations: %v", err)
	}
}

func TestDispatchRetryOnServerError(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	var attemptCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attemptCount.Add(1)
		if attempt <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal server error"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	event := Event{
		Name:      "video.commented",
		Timestamp: time.Now(),
		Data:      map[string]any{"videoId": "v1"},
	}

	expectDeliveryLog(mock, "video.commented", 1)
	expectDeliveryLog(mock, "video.commented", 2)
	expectDeliveryLog(mock, "video.commented", 3)

	client := New(mock)
	client.retryDelays = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}

	err = client.Dispatch(context.Background(), "user-1", Config{URL: server.URL, Secret: "secret"}, event)
	if err != nil {
		t.Fatalf("expected no error after successful retry, got %v", err)
	}

	if attemptCount.Load() != 3 {
		t.Errorf("expected 3 attempts, got %d", attemptCount.Load())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet mock expectations: %v", err)
	}
}

func TestDispatchAllRetriesFail(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	var attemptCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attemptCount.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway"))
	}))
	defer server.Close()

	event := Event{
		Name:      "video.viewed",
		Timestamp: time.Now(),
		Data:      map[string]any{"videoId": "v2"},
	}

	expectDeliveryLog(mock, "video.viewed", 1)
	expectDeliveryLog(mock, "video.viewed", 2)
	expectDeliveryLog(mock, "video.viewed", 3)

	client := New(mock)
	client.retryDelays = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}

	err = client.Dispatch(context.Background(), "user-1", Config{URL: server.URL, Secret: "secret"}, event)
	if err == nil {
		t.Fatal("expected error after all retries failed, got nil")
	}

	if !strings.Contains(err.Error(), "502") {
		t.Errorf("expected error to mention status 502, got: %s", err.Error())
	}

	if attemptCount.Load() != 3 {
		t.Errorf("expected 3 attempts, got %d", attemptCount.Load())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet mock expectations: %v", err)
	}
}

func TestDispatchConnectionError(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	// Start a server then immediately close it to get a guaranteed connection-refused error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := server.URL
	server.Close()

	event := Event{
		Name:      "video.viewed",
		Timestamp: time.Now(),
		Data:      map[string]any{"videoId": "v3"},
	}

	expectDeliveryLog(mock, "video.viewed", 1)
	expectDeliveryLog(mock, "video.viewed", 2)
	expectDeliveryLog(mock, "video.viewed", 3)

	client := New(mock)
	client.retryDelays = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}

	err = client.Dispatch(context.Background(), "user-1", Config{URL: unreachableURL, Secret: "secret"}, event)
	if err == nil {
		t.Fatal("expected error for unreachable URL, got nil")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet mock expectations: %v", err)
	}
}

func TestResponseBodyTruncation(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	longBody := strings.Repeat("x", 2000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(longBody))
	}))
	defer server.Close()

	event := Event{
		Name:      "video.viewed",
		Timestamp: time.Now(),
		Data:      map[string]any{},
	}

	expectDeliveryLog(mock, "video.viewed", 1)

	client := New(mock)
	client.retryDelays = []time.Duration{1 * time.Millisecond, 1 * time.Millisecond}

	err = client.Dispatch(context.Background(), "user-1", Config{URL: server.URL, Secret: "secret"}, event)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	// Verify the constant is set correctly
	if maxResponseBodyBytes != 1024 {
		t.Errorf("expected maxResponseBodyBytes to be 1024, got %d", maxResponseBodyBytes)
	}

	// Directly test doPost to verify truncation behavior
	statusCode, respBody, postErr := client.doPost(context.Background(), Config{URL: server.URL}, []byte("{}"), "sha256=test")
	if postErr != nil {
		t.Fatalf("doPost error: %v", postErr)
	}
	if statusCode == nil || *statusCode != 200 {
		t.Fatalf("expected status 200, got %v", statusCode)
	}
	if len(respBody) != maxResponseBodyBytes {
		t.Errorf("expected response body truncated to %d bytes, got %d bytes", maxResponseBodyBytes, len(respBody))
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet mock expectations: %v", err)
	}
}

func TestDispatchSendsCustomHeaders(t *testing.T) {
	allowLocalDispatch(t)
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	var received http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	expectDeliveryLog(mock, "video.viewed", 1)

	cfg := Config{
		URL:     server.URL,
		Secret:  "secret",
		Headers: map[string]string{"Authorization": "Bearer tok-123", "x-api-key": "k"},
	}
	if err := New(mock).Dispatch(context.Background(), "user-1", cfg, Event{Name: "video.viewed"}); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if got := received.Get("Authorization"); got != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer tok-123")
	}
	if got := received.Get("X-Api-Key"); got != "k" {
		t.Errorf("X-Api-Key = %q, want %q", got, "k")
	}
	if received.Get("X-Webhook-Signature") == "" {
		t.Error("signature header missing")
	}
}

func TestValidateHeaders(t *testing.T) {
	tooMany := map[string]string{}
	for i := 0; i <= MaxHeaders; i++ {
		tooMany[fmt.Sprintf("X-H%d", i)] = "v"
	}
	tests := []struct {
		name    string
		headers map[string]string
		wantErr bool
	}{
		{"empty", nil, false},
		{"auth token", map[string]string{"Authorization": "Bearer abc", "X-API-Key": "k"}, false},
		{"reserved signature", map[string]string{"x-webhook-signature": "forged"}, true},
		{"reserved content type", map[string]string{"Content-Type": "text/plain"}, true},
		{"reserved host", map[string]string{"Host": "internal"}, true},
		{"invalid name", map[string]string{"Bad Header": "v"}, true},
		{"empty name", map[string]string{"": "v"}, true},
		{"newline in value", map[string]string{"X-Token": "a\r\nX-Evil: 1"}, true},
		{"value too long", map[string]string{"X-Token": strings.Repeat("a", MaxHeaderValueLength+1)}, true},
		{"too many", tooMany, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if msg := ValidateHeaders(tt.headers); (msg != "") != tt.wantErr {
				t.Errorf("ValidateHeaders() = %q, wantErr %v", msg, tt.wantErr)
			}
		})
	}
}
