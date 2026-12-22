package video

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAIClient_GenerateSummary(t *testing.T) {
	summaryJSON := `{"summary":"This video covers Go testing patterns.","chapters":[{"title":"Introduction to Testing","start":0},{"title":"Writing Table Tests","start":45.5},{"title":"Mocking Dependencies","start":120}]}`

	var receivedModel string
	var receivedAuth string
	var receivedContentType string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		receivedContentType = r.Header.Get("Content-Type")

		body, _ := io.ReadAll(r.Body)
		var req chatRequest
		_ = json.Unmarshal(body, &req)
		receivedModel = req.Model

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: summaryJSON}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "test-api-key", "gpt-4", 0)
	result, err := client.GenerateSummary(context.Background(), "00:00 Hello world 00:45 Testing patterns", "")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary != "This video covers Go testing patterns." {
		t.Errorf("summary = %q, want %q", result.Summary, "This video covers Go testing patterns.")
	}

	if len(result.Chapters) != 3 {
		t.Fatalf("chapter count = %d, want 3", len(result.Chapters))
	}

	if result.Chapters[0].Title != "Introduction to Testing" {
		t.Errorf("chapter[0].title = %q, want %q", result.Chapters[0].Title, "Introduction to Testing")
	}
	if result.Chapters[0].Start != 0 {
		t.Errorf("chapter[0].start = %f, want 0", result.Chapters[0].Start)
	}
	if result.Chapters[1].Start != 45.5 {
		t.Errorf("chapter[1].start = %f, want 45.5", result.Chapters[1].Start)
	}

	if receivedAuth != "Bearer test-api-key" {
		t.Errorf("Authorization = %q, want %q", receivedAuth, "Bearer test-api-key")
	}
	if receivedContentType != "application/json" {
		t.Errorf("Content-Type = %q, want %q", receivedContentType, "application/json")
	}
	if receivedModel != "gpt-4" {
		t.Errorf("model = %q, want %q", receivedModel, "gpt-4")
	}
}

func TestAIClient_GenerateSummary_MarkdownFence(t *testing.T) {
	fencedJSON := "```json\n{\"summary\":\"A fenced response.\",\"chapters\":[{\"title\":\"Start Here\",\"start\":0}]}\n```"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: fencedJSON}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	result, err := client.GenerateSummary(context.Background(), "transcript", "")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary != "A fenced response." {
		t.Errorf("summary = %q, want %q", result.Summary, "A fenced response.")
	}

	if len(result.Chapters) != 1 {
		t.Fatalf("chapter count = %d, want 1", len(result.Chapters))
	}

	if result.Chapters[0].Title != "Start Here" {
		t.Errorf("chapter[0].title = %q, want %q", result.Chapters[0].Title, "Start Here")
	}
}

func TestAIClient_GenerateSummary_InvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: "this is not json at all"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateSummary(context.Background(), "transcript", "")

	if err == nil {
		t.Fatal("expected error for invalid JSON, got nil")
	}
}

func TestAIClient_GenerateSummary_EmptyChoices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateSummary(context.Background(), "transcript", "")

	if err == nil {
		t.Fatal("expected error for empty choices, got nil")
	}

	expected := "AI API returned empty choices"
	if err.Error() != expected {
		t.Errorf("error = %q, want %q", err.Error(), expected)
	}
}

func TestAIClient_GenerateSummary_HTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "bad-key", "model", 0)
	_, err := client.GenerateSummary(context.Background(), "transcript", "")

	if err == nil {
		t.Fatal("expected error for 401 response, got nil")
	}

	if got := err.Error(); !contains(got, "401") {
		t.Errorf("error = %q, want it to contain %q", got, "401")
	}
}

func TestIsAutoGeneratedTitle(t *testing.T) {
	tests := []struct {
		title string
		want  bool
	}{
		{"Recording 2/20/2026 3:45:12 PM", true},
		{"Recording 1/1/2025", true},
		{"Untitled Recording", true},
		{"Untitled Video", true},
		{"My Custom Title", false},
		{"Recording notes about project", false},
		{"", false},
		{"Product Demo", false},
	}

	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			got := isAutoGeneratedTitle(tt.title)
			if got != tt.want {
				t.Errorf("isAutoGeneratedTitle(%q) = %v, want %v", tt.title, got, tt.want)
			}
		})
	}
}

func TestGenerateTitle(t *testing.T) {
	var receivedModel string
	var receivedMessages []chatMessage

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req chatRequest
		_ = json.Unmarshal(body, &req)
		receivedModel = req.Model
		receivedMessages = req.Messages

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: "Go Testing Patterns Overview"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "test-key", "gpt-4", 0)
	title, err := client.GenerateTitle(context.Background(), "[00:00] Hello world\n[00:45] Testing patterns", "English")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if title != "Go Testing Patterns Overview" {
		t.Errorf("title = %q, want %q", title, "Go Testing Patterns Overview")
	}

	if receivedModel != "gpt-4" {
		t.Errorf("model = %q, want %q", receivedModel, "gpt-4")
	}

	if len(receivedMessages) != 2 {
		t.Fatalf("message count = %d, want 2", len(receivedMessages))
	}

	if receivedMessages[0].Role != "system" {
		t.Errorf("messages[0].role = %q, want %q", receivedMessages[0].Role, "system")
	}

	if !strings.HasPrefix(receivedMessages[0].Content, titleSystemPrompt) {
		t.Errorf("messages[0].content = %q, want titleSystemPrompt", receivedMessages[0].Content)
	}
}

func TestGenerateTitleTrimsQuotes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: `"Product Demo Walkthrough"`}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	title, err := client.GenerateTitle(context.Background(), "transcript", "English")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if title != "Product Demo Walkthrough" {
		t.Errorf("title = %q, want %q", title, "Product Demo Walkthrough")
	}
}

func TestGenerateTitleTruncates(t *testing.T) {
	longTitle := ""
	for i := 0; i < 250; i++ {
		longTitle += "a"
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: longTitle}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	title, err := client.GenerateTitle(context.Background(), "transcript", "English")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(title) != 200 {
		t.Errorf("title length = %d, want 200", len(title))
	}
}

func TestGenerateDocument(t *testing.T) {
	documentContent := "## Introduction\n\nThis video covers Go testing patterns.\n\n## Key Takeaways\n\n- Use table-driven tests\n- Mock external dependencies"

	var receivedMessages []chatMessage

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req chatRequest
		_ = json.Unmarshal(body, &req)
		receivedMessages = req.Messages

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: documentContent}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "test-key", "gpt-4", 0)
	result, err := client.GenerateDocument(context.Background(), "[00:00] Hello world\n[00:45] Testing patterns", "English")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != documentContent {
		t.Errorf("document = %q, want %q", result, documentContent)
	}

	if len(receivedMessages) != 2 {
		t.Fatalf("message count = %d, want 2", len(receivedMessages))
	}

	if receivedMessages[0].Role != "system" {
		t.Errorf("messages[0].role = %q, want %q", receivedMessages[0].Role, "system")
	}

	if !strings.HasPrefix(receivedMessages[0].Content, documentSystemPrompt) {
		t.Errorf("system prompt should start with the document prompt, got %q", receivedMessages[0].Content)
	}

	if receivedMessages[1].Content != "[00:00] Hello world\n[00:45] Testing patterns" {
		t.Errorf("messages[1].content = %q, want transcript", receivedMessages[1].Content)
	}
}

func TestGenerateDocument_StripsFences(t *testing.T) {
	innerContent := "## Introduction\n\nThis is a document.\n\n## Key Takeaways\n\n- Point one"
	fencedContent := "```markdown\n" + innerContent + "\n```"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: fencedContent}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	result, err := client.GenerateDocument(context.Background(), "transcript", "English")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result != innerContent {
		t.Errorf("document = %q, want %q", result, innerContent)
	}

	if strings.Contains(result, "```") {
		t.Errorf("result still contains markdown fences")
	}
}

// Asked to work the language out while writing, the model often picked a wrong
// one, so an unknown language is detected first and then stated in the prompt.
func TestGenerate_DetectsUnknownLanguage(t *testing.T) {
	generate := map[string]func(*AIClient) (string, error){
		"title":    func(c *AIClient) (string, error) { return c.GenerateTitle(context.Background(), "transcript", "") },
		"document": func(c *AIClient) (string, error) { return c.GenerateDocument(context.Background(), "transcript", "") },
	}
	for name, run := range generate {
		for _, tc := range []struct {
			detected string
			wantErr  bool
		}{
			{`{"language":"German"}`, false},
			{"```json\n{\"language\":\"German\"}\n```", false},
			{`{"language":" "}`, true},
			{"German", true},
		} {
			t.Run(name+" "+tc.detected, func(t *testing.T) {
				var prompts []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req chatRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					prompts = append(prompts, req.Messages[0].Content)
					reply := "Leuchtturm"
					if len(prompts) == 1 {
						reply = tc.detected
					}
					_ = json.NewEncoder(w).Encode(chatResponse{Choices: []chatChoice{{Message: chatMessage{Role: "assistant", Content: reply}}}})
				}))
				defer server.Close()

				got, err := run(NewAIClient(server.URL, "key", "model", 0))
				if tc.wantErr {
					// Writing on without the language is the bug, so it must not.
					if err == nil || len(prompts) != 1 {
						t.Fatalf("expected an error after detection, got %q, %v, %d calls", got, err, len(prompts))
					}
					return
				}
				if err != nil || got != "Leuchtturm" {
					t.Fatalf("got %q, %v", got, err)
				}
				if len(prompts) != 2 || !strings.Contains(prompts[1], "The transcript language is German.") {
					t.Errorf("detected language missing from the prompt: %q", prompts)
				}
			})
		}
	}
}

func TestGenerateDocument_WithLanguage(t *testing.T) {
	var receivedPrompt string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		receivedPrompt = req.Messages[0].Content

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: "## Document"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateDocument(context.Background(), "transcript", "Romanian")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(receivedPrompt, "Romanian") {
		t.Errorf("system prompt should contain language name, got: %s", receivedPrompt)
	}
}

func TestGenerateSummary_WithLanguage(t *testing.T) {
	var receivedPrompt string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		receivedPrompt = req.Messages[0].Content

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: `{"summary":"x","chapters":[]}`}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateSummary(context.Background(), "transcript", "Romanian")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(receivedPrompt, "Romanian") {
		t.Errorf("system prompt should contain language name, got: %s", receivedPrompt)
	}
}

func TestGenerateSummary_EmptyLanguageOmitsHint(t *testing.T) {
	var receivedPrompt string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		receivedPrompt = req.Messages[0].Content

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: `{"summary":"x","chapters":[]}`}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateSummary(context.Background(), "transcript", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if strings.Contains(receivedPrompt, "The transcript language is") {
		t.Errorf("empty language should not add explicit language hint, got: %s", receivedPrompt)
	}
	// Without a hint the model has to commit to a language before it writes.
	language, summary := strings.Index(receivedPrompt, `"language":`), strings.Index(receivedPrompt, `"summary":`)
	if language < 0 || language > summary {
		t.Errorf("prompt should ask for the language before the summary, got: %s", receivedPrompt)
	}
}

func TestResolveLanguageName(t *testing.T) {
	tests := []struct {
		code, want string
	}{
		{"", ""},
		{"auto", ""},
		{"en", "English"},
		{"ro", "Romanian"},
	}
	for _, tc := range tests {
		got := resolveLanguageName(tc.code)
		if got != tc.want {
			t.Errorf("resolveLanguageName(%q) = %q, want %q", tc.code, got, tc.want)
		}
	}
}

func TestGenerateTitle_WithLanguage(t *testing.T) {
	var receivedPrompt string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		receivedPrompt = req.Messages[0].Content

		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: "Titlu"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := NewAIClient(server.URL, "key", "model", 0)
	_, err := client.GenerateTitle(context.Background(), "transcript", "Romanian")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(receivedPrompt, "Romanian") {
		t.Errorf("system prompt should contain language name, got: %s", receivedPrompt)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
