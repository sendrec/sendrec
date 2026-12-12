package email

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestMain blanks PATH for the whole package so no test can ever invoke the
// real sendmail(8) binary on a dev machine. Tests that need the sendmail
// fallback path simulate availability via the unexported sendmailAvailable
// flag; the actual exec.LookPath inside sendViaSendmail then fails and the
// fallback returns nil gracefully.
func TestMain(m *testing.M) {
	_ = os.Setenv("PATH", "")
	os.Exit(m.Run())
}

func handleExistingSubscriber(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	if r.URL.Path != "/api/subscribers" {
		return false
	}
	if r.Method != http.MethodGet {
		t.Errorf("unexpected subscriber method: %s", r.Method)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return true
	}
	response := map[string]any{
		"data": map[string]any{
			"results": []map[string]string{{"email": r.URL.Query().Get("search")}},
		},
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		t.Errorf("encode subscriber response: %v", err)
	}
	return true
}

func TestSendPasswordReset_Success(t *testing.T) {
	var receivedBody txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		if r.URL.Path != "/api/tx" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "secret" {
			t.Errorf("unexpected auth: %s:%s", user, pass)
		}
		if err := json.NewDecoder(r.Body).Decode(&receivedBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data": true}`))
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:    srv.URL,
		Username:   "admin",
		Password:   "secret",
		TemplateID: 5,
	})

	err := client.SendPasswordReset(context.Background(), "alice@example.com", "Alice", "https://app.sendrec.eu/reset-password?token=abc123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if receivedBody.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected subscriber email %q, got %q", "alice@example.com", receivedBody.SubscriberEmail)
	}
	if receivedBody.TemplateID != 5 {
		t.Errorf("expected template ID 5, got %d", receivedBody.TemplateID)
	}
	resetLink, ok := receivedBody.Data["resetLink"]
	if !ok || resetLink != "https://app.sendrec.eu/reset-password?token=abc123" {
		t.Errorf("expected resetLink in data, got %v", receivedBody.Data)
	}
}

func TestSendPasswordReset_ServerError_FallsBackToSendmail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:         srv.URL,
		Username:        "admin",
		Password:        "secret",
		TemplateID:      5,
		SendmailEnabled: true,
	})
	client.sendmailAvailable = true // pretend sendmail is on PATH regardless of CI environment

	// Listmonk 500 triggers sendmail fallback (graceful, no error)
	err := client.SendPasswordReset(context.Background(), "alice@example.com", "Alice", "https://example.com/reset")
	if err != nil {
		t.Fatalf("expected graceful fallback, got error: %v", err)
	}
}

func TestSendCommentNotification_UsesCommentTemplateID(t *testing.T) {
	var received txRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		TemplateID:        10,
		CommentTemplateID: 42,
	})

	err := client.SendCommentNotification(context.Background(),
		"alice@example.com", "Alice", "My Video", "Bob", "Nice video!", "https://example.com/watch/abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 42 {
		t.Errorf("expected template_id=42, got %d", received.TemplateID)
	}
}

func TestSendCommentNotification_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		CommentTemplateID: 0,
	})

	err := client.SendCommentNotification(context.Background(),
		"alice@example.com", "Alice", "My Video", "Bob", "Nice video!", "https://example.com/watch/abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
}

func TestSendPasswordReset_StillUsesTemplateID(t *testing.T) {
	var received txRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		TemplateID:        10,
		CommentTemplateID: 42,
	})

	err := client.SendPasswordReset(context.Background(),
		"alice@example.com", "Alice", "https://example.com/reset/token123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 10 {
		t.Errorf("expected template_id=10, got %d", received.TemplateID)
	}
}

func TestSendViewNotification_Success(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
	})

	err := client.SendViewNotification(context.Background(),
		"alice@example.com", "Alice", "My Video", "https://example.com/watch/abc", 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 99 {
		t.Errorf("expected template_id=99, got %d", received.TemplateID)
	}
	if received.Data["videoTitle"] != "My Video" {
		t.Errorf("expected videoTitle=My Video, got %s", received.Data["videoTitle"])
	}
	if received.Data["viewCount"] != "5" {
		t.Errorf("expected viewCount=5, got %s", received.Data["viewCount"])
	}
	if received.Data["isDigest"] != "false" {
		t.Errorf("expected isDigest=false, got %s", received.Data["isDigest"])
	}
}

func TestSendViewNotification_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 0,
	})

	err := client.SendViewNotification(context.Background(),
		"alice@example.com", "Alice", "My Video", "https://example.com/watch/abc", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
}

func TestSendDigestNotification_Success(t *testing.T) {
	var receivedRaw json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		receivedRaw = body
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
	})

	videos := []DigestVideoSummary{
		{Title: "Video One", ViewCount: 10, CommentCount: 2, WatchURL: "https://example.com/watch/abc"},
		{Title: "Video Two", ViewCount: 3, CommentCount: 1, WatchURL: "https://example.com/watch/def"},
	}

	err := client.SendDigestNotification(context.Background(), "alice@example.com", "Alice", videos)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed struct {
		TemplateID int `json:"template_id"`
		Data       struct {
			IsDigest      string               `json:"isDigest"`
			TotalViews    string               `json:"totalViews"`
			TotalComments string               `json:"totalComments"`
			Videos        []DigestVideoSummary `json:"videos"`
		} `json:"data"`
	}
	if err := json.Unmarshal(receivedRaw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if parsed.TemplateID != 99 {
		t.Errorf("expected template_id=99, got %d", parsed.TemplateID)
	}
	if parsed.Data.IsDigest != "true" {
		t.Errorf("expected isDigest=true, got %s", parsed.Data.IsDigest)
	}
	if parsed.Data.TotalViews != "13" {
		t.Errorf("expected totalViews=13, got %s", parsed.Data.TotalViews)
	}
	if parsed.Data.TotalComments != "3" {
		t.Errorf("expected totalComments=3, got %s", parsed.Data.TotalComments)
	}
	if len(parsed.Data.Videos) != 2 {
		t.Fatalf("expected 2 videos, got %d", len(parsed.Data.Videos))
	}
	if parsed.Data.Videos[0].Title != "Video One" {
		t.Errorf("expected first video title 'Video One', got %q", parsed.Data.Videos[0].Title)
	}
	if parsed.Data.Videos[0].ViewCount != 10 {
		t.Errorf("expected first video 10 views, got %d", parsed.Data.Videos[0].ViewCount)
	}
	if parsed.Data.Videos[0].CommentCount != 2 {
		t.Errorf("expected first video 2 comments, got %d", parsed.Data.Videos[0].CommentCount)
	}
}

func TestAllowlist_EmptyAllowsAll(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
	})

	_ = client.SendViewNotification(context.Background(),
		"anyone@anywhere.com", "Anyone", "Video", "https://example.com/watch/abc", 1)

	if !serverHit {
		t.Error("expected email to be sent when allowlist is empty")
	}
}

func TestAllowlist_BlocksNonMatchingEmail(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
		Allowlist:      []string{"@sendrec.eu"},
	})

	err := client.SendViewNotification(context.Background(),
		"stranger@example.com", "Stranger", "Video", "https://example.com/watch/abc", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if serverHit {
		t.Error("expected email to be blocked for non-matching address")
	}
}

func TestAllowlist_AllowsDomainMatch(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
		Allowlist:      []string{"@sendrec.eu"},
	})

	_ = client.SendViewNotification(context.Background(),
		"alice@sendrec.eu", "Alice", "Video", "https://example.com/watch/abc", 1)

	if !serverHit {
		t.Error("expected email to be sent for domain match")
	}
}

func TestAllowlist_AllowsExactEmailMatch(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
		Allowlist:      []string{"alice@example.com"},
	})

	_ = client.SendViewNotification(context.Background(),
		"alice@example.com", "Alice", "Video", "https://example.com/watch/abc", 1)

	if !serverHit {
		t.Error("expected email to be sent for exact email match")
	}
}

func TestAllowlist_MultipleDomains(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
		Allowlist:      []string{"@sendrec.eu", "bob@test.com"},
	})

	_ = client.SendViewNotification(context.Background(),
		"bob@test.com", "Bob", "Video", "https://example.com/watch/abc", 1)

	if !serverHit {
		t.Error("expected email to be sent for exact match in multi-entry allowlist")
	}
}

func TestAllowlist_BlocksAllSendMethods(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		TemplateID:        1,
		CommentTemplateID: 2,
		ViewTemplateID:    3,
		Allowlist:         []string{"@sendrec.eu"},
	})

	_ = client.SendPasswordReset(context.Background(),
		"blocked@example.com", "Blocked", "https://example.com/reset")
	if serverHit {
		t.Error("expected SendPasswordReset to be blocked")
	}

	serverHit = false
	_ = client.SendCommentNotification(context.Background(),
		"blocked@example.com", "Blocked", "Video", "Bob", "Nice!", "https://example.com/watch/abc")
	if serverHit {
		t.Error("expected SendCommentNotification to be blocked")
	}

	serverHit = false
	_ = client.SendViewNotification(context.Background(),
		"blocked@example.com", "Blocked", "Video", "https://example.com/watch/abc", 1)
	if serverHit {
		t.Error("expected SendViewNotification to be blocked")
	}
}

func TestAllowlist_CaseInsensitive(t *testing.T) {
	serverHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "user",
		Password:       "pass",
		ViewTemplateID: 99,
		Allowlist:      []string{"@SendRec.EU"},
	})

	_ = client.SendViewNotification(context.Background(),
		"Alice@sendrec.eu", "Alice", "Video", "https://example.com/watch/abc", 1)

	if !serverHit {
		t.Error("expected case-insensitive domain match")
	}
}

func TestSendConfirmation_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		ConfirmTemplateID: 7,
		Allowlist:         []string{"@sendrec.eu"},
	})

	err := client.SendConfirmation(context.Background(),
		"stranger@example.com", "Stranger", "https://app.sendrec.eu/confirm-email?token=abc123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 7 {
		t.Errorf("expected template_id=7, got %d", received.TemplateID)
	}
	if received.SubscriberEmail != "stranger@example.com" {
		t.Errorf("expected subscriber email stranger@example.com, got %q", received.SubscriberEmail)
	}
	confirmLink, ok := received.Data["confirmLink"]
	if !ok || confirmLink != "https://app.sendrec.eu/confirm-email?token=abc123" {
		t.Errorf("expected confirmLink in data, got %v", received.Data)
	}
}

func TestSendConfirmation_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		ConfirmTemplateID: 0,
	})

	err := client.SendConfirmation(context.Background(),
		"alice@example.com", "Alice", "https://example.com/confirm-email?token=abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
}

func TestSendWelcome_Success(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		WelcomeTemplateID: 8,
	})

	err := client.SendWelcome(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu/dashboard")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 8 {
		t.Errorf("expected template_id=8, got %d", received.TemplateID)
	}
	if received.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected subscriber email alice@example.com, got %q", received.SubscriberEmail)
	}
	if received.Data["name"] != "Alice" {
		t.Errorf("expected name=Alice, got %v", received.Data["name"])
	}
	if received.Data["dashboardURL"] != "https://app.sendrec.eu/dashboard" {
		t.Errorf("expected dashboardURL, got %v", received.Data["dashboardURL"])
	}
	if received.Data["githubURL"] != "https://github.com/sendrec/sendrec" {
		t.Errorf("expected githubURL, got %v", received.Data["githubURL"])
	}
}

func TestSendWelcome_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		WelcomeTemplateID: 0,
	})

	err := client.SendWelcome(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu/dashboard")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
	if !strings.Contains(received.Body, "github.com/sendrec/sendrec") {
		t.Error("expected GitHub star link in fallback welcome body")
	}
}

func TestSendWelcome_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "user",
		Password:          "pass",
		WelcomeTemplateID: 8,
		Allowlist:         []string{"@sendrec.eu"},
	})

	err := client.SendWelcome(context.Background(),
		"stranger@example.com", "Stranger", "https://app.sendrec.eu/dashboard")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "stranger@example.com" {
		t.Errorf("expected welcome email to bypass allowlist, got %q", received.SubscriberEmail)
	}
}

func TestSendOnboardingDay2_Success(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay2TemplateID: 20,
	})

	err := client.SendOnboardingDay2(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 20 {
		t.Errorf("expected template_id=20, got %d", received.TemplateID)
	}
	if received.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected subscriber email alice@example.com, got %q", received.SubscriberEmail)
	}
	if received.Data["name"] != "Alice" {
		t.Errorf("expected name=Alice, got %v", received.Data["name"])
	}
	if received.Data["dashboardURL"] != "https://app.sendrec.eu" {
		t.Errorf("expected dashboardURL, got %v", received.Data["dashboardURL"])
	}
}

func TestSendOnboardingDay2_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay2TemplateID: 0,
	})

	err := client.SendOnboardingDay2(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
}

func TestSendOnboardingDay2_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay2TemplateID: 20,
		Allowlist:                []string{"@sendrec.eu"},
	})

	err := client.SendOnboardingDay2(context.Background(),
		"stranger@example.com", "Stranger", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "stranger@example.com" {
		t.Errorf("expected onboarding day 2 email to bypass allowlist, got %q", received.SubscriberEmail)
	}
}

func TestSendOnboardingDay7_Success(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay7TemplateID: 21,
	})

	err := client.SendOnboardingDay7(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.TemplateID != 21 {
		t.Errorf("expected template_id=21, got %d", received.TemplateID)
	}
	if received.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected subscriber email alice@example.com, got %q", received.SubscriberEmail)
	}
	if received.Data["name"] != "Alice" {
		t.Errorf("expected name=Alice, got %v", received.Data["name"])
	}
	if received.Data["dashboardURL"] != "https://app.sendrec.eu" {
		t.Errorf("expected dashboardURL, got %v", received.Data["dashboardURL"])
	}
}

func TestSendOnboardingDay7_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay7TemplateID: 0,
	})

	err := client.SendOnboardingDay7(context.Background(),
		"alice@example.com", "Alice", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
}

func TestSendOnboardingDay7_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                  srv.URL,
		Username:                 "user",
		Password:                 "pass",
		OnboardingDay7TemplateID: 21,
		Allowlist:                []string{"@sendrec.eu"},
	})

	err := client.SendOnboardingDay7(context.Background(),
		"stranger@example.com", "Stranger", "https://app.sendrec.eu")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "stranger@example.com" {
		t.Errorf("expected onboarding day 7 email to bypass allowlist, got %q", received.SubscriberEmail)
	}
}

func TestSendRetentionWarning_ReusesExistingListmonkSubscriber(t *testing.T) {
	var lookupRequests, createRequests, txRequests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/subscribers":
			if r.Method == http.MethodGet {
				lookupRequests++
				if got := r.URL.Query().Get("search"); got != "alice@example.com" {
					t.Errorf("unexpected subscriber search: %q", got)
				}
				_, _ = w.Write([]byte(`{"data":{"results":[{"email":"alice@example.com"}]}}`))
				return
			}
			createRequests++
			w.WriteHeader(http.StatusInternalServerError)
		case "/api/tx":
			txRequests++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                    srv.URL,
		RetentionWarningTemplateID: 15,
	})

	err := client.SendRetentionWarning(context.Background(),
		"alice@example.com", []RetentionVideoSummary{{Title: "Video"}}, "2026-04-01")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lookupRequests != 1 {
		t.Errorf("expected one subscriber lookup, got %d", lookupRequests)
	}
	if createRequests != 0 {
		t.Errorf("expected no subscriber creation request, got %d", createRequests)
	}
	if txRequests != 1 {
		t.Errorf("expected one transactional send, got %d", txRequests)
	}
}

func TestSendPasswordReset_CreatesMissingListmonkSubscriber(t *testing.T) {
	var created subscriberRequest
	var txRequests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/subscribers" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"data":{"results":[]}}`))
		case r.URL.Path == "/api/subscribers" && r.Method == http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Fatalf("decode subscriber: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/tx":
			txRequests++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := New(Config{BaseURL: srv.URL, TemplateID: 5})
	err := client.SendPasswordReset(context.Background(),
		"alice@example.com", "Alice", "https://example.com/reset")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if created.Email != "alice@example.com" || created.Name != "Alice" || created.Status != "enabled" {
		t.Errorf("unexpected subscriber: %+v", created)
	}
	if txRequests != 1 {
		t.Errorf("expected one transactional send, got %d", txRequests)
	}
}

func TestSendRetentionWarning_Success(t *testing.T) {
	var receivedRaw json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		receivedRaw = body
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                    srv.URL,
		Username:                   "user",
		Password:                   "pass",
		RetentionWarningTemplateID: 15,
	})

	videos := []RetentionVideoSummary{
		{Title: "Video One", WatchURL: "https://example.com/watch/abc"},
		{Title: "Video Two", WatchURL: "https://example.com/watch/def"},
	}

	err := client.SendRetentionWarning(context.Background(), "alice@example.com", videos, "2026-04-01")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed struct {
		SubscriberEmail string `json:"subscriber_email"`
		TemplateID      int    `json:"template_id"`
		Data            struct {
			Videos     []RetentionVideoSummary `json:"videos"`
			ExpiryDate string                  `json:"expiryDate"`
		} `json:"data"`
	}
	if err := json.Unmarshal(receivedRaw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if parsed.TemplateID != 15 {
		t.Errorf("expected template_id=15, got %d", parsed.TemplateID)
	}
	if parsed.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected subscriber email alice@example.com, got %q", parsed.SubscriberEmail)
	}
	if parsed.Data.ExpiryDate != "2026-04-01" {
		t.Errorf("expected expiryDate=2026-04-01, got %s", parsed.Data.ExpiryDate)
	}
	if len(parsed.Data.Videos) != 2 {
		t.Fatalf("expected 2 videos, got %d", len(parsed.Data.Videos))
	}
	if parsed.Data.Videos[0].Title != "Video One" {
		t.Errorf("expected first video title 'Video One', got %q", parsed.Data.Videos[0].Title)
	}
	if parsed.Data.Videos[0].WatchURL != "https://example.com/watch/abc" {
		t.Errorf("expected first video watchURL, got %q", parsed.Data.Videos[0].WatchURL)
	}
}

func TestSendRetentionWarning_FallbackBodyWhenTemplateIDZero(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &received)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                    srv.URL,
		Username:                   "user",
		Password:                   "pass",
		RetentionWarningTemplateID: 0,
	})

	err := client.SendRetentionWarning(context.Background(),
		"alice@example.com", []RetentionVideoSummary{{Title: "V", WatchURL: "https://example.com/watch/abc"}}, "2026-04-01")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if received.TemplateID != 0 {
		t.Errorf("expected template_id=0, got %d", received.TemplateID)
	}
	if received.Body == "" {
		t.Error("expected inline body when template ID is zero")
	}
	// Paying does not stop retention; pinning or turning retention off does.
	if strings.Contains(received.Body, "Upgrade") {
		t.Errorf("body suggests upgrading, which does not prevent deletion: %s", received.Body)
	}
	for _, want := range []string{"pin", "Data Retention", "Off"} {
		if !strings.Contains(received.Body, want) {
			t.Errorf("body should mention %q: %s", want, received.Body)
		}
	}
}

func TestSendRetentionWarning_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:                    srv.URL,
		Username:                   "user",
		Password:                   "pass",
		RetentionWarningTemplateID: 15,
		Allowlist:                  []string{"@sendrec.eu"},
	})

	err := client.SendRetentionWarning(context.Background(),
		"stranger@example.com",
		[]RetentionVideoSummary{{Title: "V", WatchURL: "https://example.com/watch/abc"}},
		"2026-04-01")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "stranger@example.com" {
		t.Errorf("expected retention warning email to bypass allowlist, got %q", received.SubscriberEmail)
	}
}

func TestParseAllowlist(t *testing.T) {
	tests := []struct {
		input    string
		expected []string
	}{
		{"", nil},
		{"@sendrec.eu", []string{"@sendrec.eu"}},
		{"@sendrec.eu,alice@test.com", []string{"@sendrec.eu", "alice@test.com"}},
		{"  @sendrec.eu , alice@test.com  ", []string{"@sendrec.eu", "alice@test.com"}},
	}

	for _, tt := range tests {
		result := ParseAllowlist(tt.input)
		if len(result) != len(tt.expected) {
			t.Errorf("ParseAllowlist(%q): got %v, want %v", tt.input, result, tt.expected)
			continue
		}
		for i := range result {
			if result[i] != tt.expected[i] {
				t.Errorf("ParseAllowlist(%q)[%d]: got %q, want %q", tt.input, i, result[i], tt.expected[i])
			}
		}
	}
}

func TestSendmail_FallbackOnListmonkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:         srv.URL,
		Username:        "admin",
		Password:        "bad-token",
		TemplateID:      5,
		SendmailEnabled: true,
	})
	client.sendmailAvailable = true

	// Listmonk returns 403, should fall back to sendmail (or skip gracefully)
	err := client.SendPasswordReset(context.Background(),
		"alice@example.com", "Alice", "https://example.com/reset")
	if err != nil {
		t.Fatalf("expected graceful fallback on Listmonk error, got: %v", err)
	}
}

func TestSendmail_FallbackWhenNoListmonk(t *testing.T) {
	client := New(Config{
		FromAddress:     "test@sendrec.eu",
		SendmailEnabled: true,
	})

	// Without Listmonk, sendmail fallback is attempted; PATH is blanked in
	// TestMain so the exec.LookPath inside sendViaSendmail fails and the
	// fallback returns nil gracefully.
	err := client.SendPasswordReset(context.Background(),
		"alice@example.com", "Alice", "https://example.com/reset")
	if err != nil {
		t.Fatalf("expected graceful fallback, got error: %v", err)
	}
}

func TestSendmail_AllEmailTypesWork(t *testing.T) {
	client := New(Config{SendmailEnabled: true})

	// All email types should work without Listmonk configured
	tests := []struct {
		name string
		fn   func() error
	}{
		{"PasswordReset", func() error {
			return client.SendPasswordReset(context.Background(), "a@b.com", "A", "https://example.com/reset")
		}},
		{"CommentNotification", func() error {
			return client.SendCommentNotification(context.Background(), "a@b.com", "A", "V", "B", "Hi", "https://example.com/watch")
		}},
		{"ViewNotification", func() error {
			return client.SendViewNotification(context.Background(), "a@b.com", "A", "V", "https://example.com/watch", 1)
		}},
		{"Confirmation", func() error {
			return client.SendConfirmation(context.Background(), "a@b.com", "A", "https://example.com/confirm")
		}},
		{"Welcome", func() error {
			return client.SendWelcome(context.Background(), "a@b.com", "A", "https://example.com")
		}},
		{"OnboardingDay2", func() error {
			return client.SendOnboardingDay2(context.Background(), "a@b.com", "A", "https://example.com")
		}},
		{"OnboardingDay7", func() error {
			return client.SendOnboardingDay7(context.Background(), "a@b.com", "A", "https://example.com")
		}},
		{"DigestNotification", func() error {
			return client.SendDigestNotification(context.Background(), "a@b.com", "A", []DigestVideoSummary{{Title: "V", ViewCount: 1}})
		}},
		{"OrgInvite", func() error {
			return client.SendOrgInvite(context.Background(), "a@b.com", "Org", "Bob", "https://example.com/invite")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.fn(); err != nil {
				t.Errorf("expected no error without Listmonk, got: %v", err)
			}
		})
	}

	// The retention warning is the exception: it must reach the owner, so it
	// fails wherever sendmail is missing rather than being dropped.
	err := client.SendRetentionWarning(context.Background(), "a@b.com", []RetentionVideoSummary{{Title: "V"}}, "2026-04-01")
	if client.HasBackend() && err != nil {
		t.Errorf("RetentionWarning via sendmail: %v", err)
	}
	if !client.HasBackend() && !errors.Is(err, ErrNoEmailBackend) {
		t.Errorf("RetentionWarning without sendmail on PATH: want ErrNoEmailBackend, got %v", err)
	}
}

func TestDeveloperEmail_BypassesAllowlist(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:        srv.URL,
		Username:       "admin",
		Password:       "secret",
		ViewTemplateID: 99,
		Allowlist:      []string{"@sendrec.eu"},
		DeveloperEmail: "dev@sendrec.eu",
	})

	// stranger@example.com would be blocked by the allowlist,
	// but DEVELOPER_EMAIL bypasses it and redirects to dev@sendrec.eu
	err := client.SendViewNotification(context.Background(),
		"stranger@example.com", "Stranger", "Video", "https://example.com/watch/abc", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "dev@sendrec.eu" {
		t.Errorf("expected email redirected to dev@sendrec.eu, got %q", received.SubscriberEmail)
	}
}

func TestDeveloperEmail_RedirectsAllEmails(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "admin",
		Password:          "secret",
		ConfirmTemplateID: 8,
		DeveloperEmail:    "dev@example.com",
	})

	err := client.SendConfirmation(context.Background(),
		"user@real.com", "Real User", "https://app.sendrec.eu/confirm?token=abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "dev@example.com" {
		t.Errorf("expected email redirected to dev@example.com, got %q", received.SubscriberEmail)
	}
}

func TestDeveloperEmail_NotSetSendsToOriginal(t *testing.T) {
	var received txRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &received); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{
		BaseURL:           srv.URL,
		Username:          "admin",
		Password:          "secret",
		ConfirmTemplateID: 8,
	})

	err := client.SendConfirmation(context.Background(),
		"user@real.com", "Real User", "https://app.sendrec.eu/confirm?token=abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if received.SubscriberEmail != "user@real.com" {
		t.Errorf("expected original email user@real.com, got %q", received.SubscriberEmail)
	}
}

// A retention warning is the owner's only notice before deletion. With no
// way to deliver it, it has not been sent, and the caller must not record it
// as sent.
func TestSendRetentionWarning_FailsWithoutBackend(t *testing.T) {
	client := New(Config{})
	err := client.SendRetentionWarning(context.Background(), "owner@example.com",
		[]RetentionVideoSummary{{Title: "Demo", WatchURL: "https://example.com/watch/x"}}, "2026-10-10")
	if !errors.Is(err, ErrNoEmailBackend) {
		t.Fatalf("want ErrNoEmailBackend, got %v", err)
	}
}

func TestSendInvoiceEmailChanged(t *testing.T) {
	var receivedRaw json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		receivedRaw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// LISTMONK_TEMPLATE_ID belongs to other mails; the notice must not use it.
	client := New(Config{BaseURL: srv.URL, Username: "user", Password: "pass", TemplateID: 42})
	if err := client.SendInvoiceEmailChanged(context.Background(), "alice@example.com", "billing@acme.com"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed struct {
		SubscriberEmail string `json:"subscriber_email"`
		TemplateID      int    `json:"template_id"`
		Body            string `json:"body"`
	}
	if err := json.Unmarshal(receivedRaw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.SubscriberEmail != "alice@example.com" {
		t.Errorf("expected the notice to go to the old address, got %q", parsed.SubscriberEmail)
	}
	if parsed.TemplateID != 0 {
		t.Errorf("expected no Listmonk template, got %d", parsed.TemplateID)
	}
	if !strings.Contains(parsed.Body, "billing@acme.com") {
		t.Errorf("expected the body to name the new address, got %q", parsed.Body)
	}
}

func TestSendViewerCode(t *testing.T) {
	var receivedRaw json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleExistingSubscriber(t, w, r) {
			return
		}
		receivedRaw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// LISTMONK_TEMPLATE_ID belongs to other mails; the code must not use it.
	client := New(Config{BaseURL: srv.URL, Username: "user", Password: "pass", TemplateID: 42})
	if err := client.SendViewerCode(context.Background(), "viewer@example.com", "042917"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed struct {
		SubscriberEmail string `json:"subscriber_email"`
		TemplateID      int    `json:"template_id"`
		Body            string `json:"body"`
	}
	if err := json.Unmarshal(receivedRaw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.SubscriberEmail != "viewer@example.com" {
		t.Errorf("expected the code to go to the viewer, got %q", parsed.SubscriberEmail)
	}
	if parsed.TemplateID != 0 {
		t.Errorf("expected no Listmonk template, got %d", parsed.TemplateID)
	}
	if !strings.Contains(parsed.Body, "042917") {
		t.Errorf("expected the body to carry the code, got %q", parsed.Body)
	}
}

func TestSendViewerCode_NoBackend(t *testing.T) {
	client := New(Config{})
	if err := client.SendViewerCode(context.Background(), "viewer@example.com", "042917"); !errors.Is(err, ErrNoEmailBackend) {
		t.Fatalf("expected ErrNoEmailBackend, got %v", err)
	}
}

func TestSendViewerCode_BlockedByAllowlist(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := New(Config{BaseURL: srv.URL, Username: "user", Password: "pass", Allowlist: []string{"@sendrec.eu"}})
	// A dropped code would leave the viewer waiting at the gate, so this must fail loudly.
	if err := client.SendViewerCode(context.Background(), "viewer@example.com", "042917"); !errors.Is(err, ErrRecipientNotAllowed) {
		t.Fatalf("expected ErrRecipientNotAllowed, got %v", err)
	}
	if called {
		t.Error("expected no request to Listmonk for a blocked recipient")
	}
}
