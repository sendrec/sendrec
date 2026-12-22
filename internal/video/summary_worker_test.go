package video

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pashagolub/pgxmock/v6"
)

func TestFormatTranscriptForLLM(t *testing.T) {
	segments := []TranscriptSegment{
		{Start: 0, End: 5, Text: "First."},
		{Start: 65, End: 70, Text: "Second."},
		{Start: 3661, End: 3670, Text: "Third."},
	}

	got := formatTranscriptForLLM(segments)
	want := "[00:00] First.\n[01:05] Second.\n[61:01] Third.\n"

	if got != want {
		t.Errorf("formatTranscriptForLLM =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatTranscriptForLLM_Truncation(t *testing.T) {
	// Build segments that would exceed maxTranscriptChars
	var segments []TranscriptSegment
	for i := 0; i < 5000; i++ {
		segments = append(segments, TranscriptSegment{
			Start: float64(i * 10),
			End:   float64(i*10 + 10),
			Text:  "This is a segment with enough text to fill up the buffer over time.",
		})
	}

	got := formatTranscriptForLLM(segments)
	if len(got) > maxTranscriptChars+200 { // small buffer for last line
		t.Errorf("formatTranscriptForLLM output too long: %d chars (max %d)", len(got), maxTranscriptChars)
	}
	if len(got) == 0 {
		t.Error("formatTranscriptForLLM returned empty string")
	}
}

func TestProcessNextSummary_SkipsTrivialTranscript(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	segments := []TranscriptSegment{
		{Start: 0, End: 5, Text: "Only one segment."},
	}
	transcriptJSON, _ := json.Marshal(segments)

	ai := NewAIClient("http://localhost", "key", "model", 0)

	mock.ExpectExec(`UPDATE videos SET summary_status = 'pending'`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	mock.ExpectQuery(`UPDATE videos SET summary_status = 'processing'`).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "transcript_json", "language", "media_version", "caption_identity"}).
				AddRow("vid-1", transcriptJSON, "auto", 2, "source.vtt"),
		)

	mock.ExpectExec(`UPDATE videos SET summary_status =`).
		WithArgs("vid-1", 2, "source.vtt", "too_short").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	processNextSummary(context.Background(), mock, ai)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestProcessNextSummary_ClaimsAndProcesses(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	segments := []TranscriptSegment{
		{Start: 0, End: 10, Text: "Hello world."},
		{Start: 10, End: 20, Text: "Testing patterns."},
	}
	transcriptJSON, _ := json.Marshal(segments)

	summaryJSON := `{"language":"English","summary":"A test video.","chapters":[{"title":"Introduction","start":0},{"title":"Testing","start":10}]}`

	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var content string
		if callCount == 1 {
			content = summaryJSON
		} else {
			var req chatRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !strings.Contains(req.Messages[0].Content, "The transcript language is English.") {
				t.Errorf("title prompt does not use the summary's language: %s", req.Messages[0].Content)
			}
			content = "Hello World Testing Patterns"
		}
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: content}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	ai := NewAIClient(server.URL, "test-key", "test-model", 0)

	// Stuck job reset
	mock.ExpectExec(`UPDATE videos SET summary_status = 'pending'`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	// Claim next pending job
	mock.ExpectQuery(`UPDATE videos SET summary_status = 'processing'`).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "transcript_json", "language", "media_version", "caption_identity"}).
				AddRow("vid-1", transcriptJSON, "auto", 2, "source.vtt"),
		)

	// Save summary result
	chaptersOut, _ := json.Marshal([]Chapter{
		{Title: "Introduction", Start: 0},
		{Title: "Testing", Start: 10},
	})
	mock.ExpectQuery(`UPDATE videos SET summary = .+, chapters = .+, summary_status = 'ready'`).
		WithArgs("vid-1", 2, "source.vtt", "A test video.", chaptersOut).
		WillReturnRows(
			pgxmock.NewRows([]string{"title"}).
				AddRow("Recording 2/20/2026 3:45:12 PM"),
		)

	// Title suggestion: save suggested title
	mock.ExpectExec(`UPDATE videos SET suggested_title = .+, updated_at = now\(\) WHERE id = \$1`).
		WithArgs("vid-1", 2, "source.vtt", "Hello World Testing Patterns").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	processNextSummary(context.Background(), mock, ai)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestProcessNextSummary_SkipsTitleForCustomTitle(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	segments := []TranscriptSegment{
		{Start: 0, End: 10, Text: "Hello world."},
		{Start: 10, End: 20, Text: "Testing patterns."},
	}
	transcriptJSON, _ := json.Marshal(segments)

	summaryJSON := `{"summary":"A test video.","chapters":[{"title":"Introduction","start":0},{"title":"Testing","start":10}]}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := chatResponse{
			Choices: []chatChoice{
				{Message: chatMessage{Role: "assistant", Content: summaryJSON}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	ai := NewAIClient(server.URL, "test-key", "test-model", 0)

	// Stuck job reset
	mock.ExpectExec(`UPDATE videos SET summary_status = 'pending'`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	// Claim next pending job
	mock.ExpectQuery(`UPDATE videos SET summary_status = 'processing'`).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "transcript_json", "language", "media_version", "caption_identity"}).
				AddRow("vid-1", transcriptJSON, "auto", 2, "source.vtt"),
		)

	// Save summary result
	chaptersOut, _ := json.Marshal([]Chapter{
		{Title: "Introduction", Start: 0},
		{Title: "Testing", Start: 10},
	})
	mock.ExpectQuery(`UPDATE videos SET summary = .+, chapters = .+, summary_status = 'ready'`).
		WithArgs("vid-1", 2, "source.vtt", "A test video.", chaptersOut).
		WillReturnRows(
			pgxmock.NewRows([]string{"title"}).
				AddRow("My Custom Title"),
		)

	processNextSummary(context.Background(), mock, ai)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestProcessNextSummary_NoPendingJobs(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	// Stuck job reset
	mock.ExpectExec(`UPDATE videos SET summary_status = 'pending'`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	// Claim query returns no rows
	mock.ExpectQuery(`UPDATE videos SET summary_status = 'processing'`).
		WillReturnRows(pgxmock.NewRows([]string{"id", "transcript_json", "language", "media_version", "caption_identity"}))

	processNextSummary(context.Background(), mock, nil)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestProcessNextSummary_AIFailure(t *testing.T) {
	checkSummaryStatus(t, []string{"Hello", "world"}, "failed", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal server error"}`))
	})
}

func TestProcessNextSummary_RejectsEmptySummary(t *testing.T) {
	long := []string{strings.Repeat("a", 25), strings.Repeat("b", 26)}
	for _, tc := range []struct {
		name    string
		content string
		texts   []string
		want    string
	}{
		{"missing", `{}`, long, "failed"},
		{"null", `{"summary":null}`, long, "failed"},
		{"51 characters", `{"summary":"","chapters":null}`, long, "failed"},
		{"whitespace", `{"summary":" \t\n","chapters":[{"title":"Intro","start":0}]}`, long, "failed"},
		{"fenced", "```json\n{\"summary\":\"\"}\n```", long, "failed"},
		{"6 characters", `{"summary":""}`, []string{"One", "two"}, "too_short"},
		{"28 characters", `{"summary":"  "}`, []string{strings.Repeat("a", 14), strings.Repeat("b", 14)}, "too_short"},
		{"44 characters", `{"summary":"","chapters":null}`, []string{"Hello world", "Hello world", "Hello world", "Hello world"}, "too_short"},
		{"50 trimmed characters", `{"summary":""}`, []string{"  " + strings.Repeat("é", 25), strings.Repeat("界", 25) + "\n"}, "too_short"},
		{"malformed response", `not JSON`, []string{"One", "two"}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkSummaryStatus(t, tc.texts, tc.want, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(chatResponse{
					Choices: []chatChoice{{Message: chatMessage{Role: "assistant", Content: tc.content}}},
				})
			})
		})
	}
}

func checkSummaryStatus(t *testing.T, texts []string, want string, handler http.HandlerFunc) {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()

	segments := make([]TranscriptSegment, len(texts))
	for i, text := range texts {
		segments[i] = TranscriptSegment{Start: float64(i), End: float64(i + 1), Text: text}
	}
	transcriptJSON, _ := json.Marshal(segments)

	server := httptest.NewServer(handler)
	defer server.Close()

	ai := NewAIClient(server.URL, "test-key", "test-model", 0)

	// Stuck job reset
	mock.ExpectExec(`UPDATE videos SET summary_status = 'pending'`).
		WillReturnResult(pgxmock.NewResult("UPDATE", 0))

	// Claim next pending job
	mock.ExpectQuery(`UPDATE videos SET summary_status = 'processing'`).
		WillReturnRows(
			pgxmock.NewRows([]string{"id", "transcript_json", "language", "media_version", "caption_identity"}).
				AddRow("vid-1", transcriptJSON, "auto", 2, "source.vtt"),
		)

	mock.ExpectExec(`UPDATE videos SET summary_status =`).
		WithArgs("vid-1", 2, "source.vtt", want).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	processNextSummary(context.Background(), mock, ai)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}
