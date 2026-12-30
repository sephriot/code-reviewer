package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sephriot/code-reviewer/internal/config"
	"github.com/sephriot/code-reviewer/internal/db"
	"github.com/sephriot/code-reviewer/internal/review"
)

func TestFollowUpRevisesReviewBeforeManualPublication(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	prID, err := d.UpsertPR(db.PullRequest{
		Repo: "org/repo", PRNumber: 15, CommitSHA: "reviewed-head", State: db.PRStateOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"claude", "agent", "codex"} {
		write(tool, "#!/bin/sh\ncat > \"$TEST_REVIEW_INPUT\" && cat \"$TEST_REVIEW_OUTPUT\"\n", 0700)
	}
	write("prompt", "Review the PR", 0600)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_REVIEW_INPUT", filepath.Join(dir, "input"))
	t.Setenv("TEST_REVIEW_OUTPUT", filepath.Join(dir, "output"))
	cfg := &config.Config{ReviewTool: "CLAUDE", ReviewPromptPath: filepath.Join(dir, "prompt"), ReviewTimeout: 10 * time.Second}
	runner := review.NewRunner(cfg)
	gh := &fakeWebGitHub{submittedID: 42, head: "reviewed-head"}
	server := New(cfg, d, gh, runner)
	reactor := review.NewReactor(cfg, d, nil, runner, nil)
	wakeups := 0
	server.SetQueueWakeup(func() { wakeups++ })
	handler := server.handler()

	runReview := func(output string) (*db.Review, string) {
		t.Helper()
		write("output", output, 0600)
		if err := reactor.ProcessQueue(context.Background()); err != nil {
			t.Fatal(err)
		}
		reviews, err := d.ListReviewsForPR(prID)
		if err != nil || len(reviews) == 0 {
			t.Fatalf("reviews = %v, err = %v", reviews, err)
		}
		prompt, err := os.ReadFile(filepath.Join(dir, "input"))
		if err != nil {
			t.Fatal(err)
		}
		return &reviews[0], string(prompt)
	}
	request := func(method, path, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	path := func(rv *db.Review, action string) string {
		return fmt.Sprintf("/api/review/%d/%s", rv.ID, action)
	}

	if _, err := d.CreateManualReviewRequest(prID); err != nil {
		t.Fatal(err)
	}
	original, _ := runReview(`{"type":"result","result":"{\"action\":\"request_changes\",\"summary\":\"Compatibility concern\",\"comments\":[{\"file\":\"main.go\",\"line\":7,\"message\":\"Check older readers\"}]}","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":1000,"cache_creation_input_tokens":15},"effort":"high","modelUsage":{"claude-test":{}},"duration_ms":73277,"total_cost_usd":0.123}`)
	detail := fmt.Sprintf("/pr/%d", prID)
	checkPage := func(want ...string) {
		t.Helper()
		page := request(http.MethodGet, detail, "", 200)
		for _, value := range want {
			if !strings.Contains(page, value) {
				t.Errorf("missing %q on PR page", value)
			}
		}
	}
	checkPage("Run follow-up review", "Claude review", "claude-test", "high effort", "1m13s", "1,045 tokens", "Est. $0.12")
	request(http.MethodPost, path(original, "follow-up"), `{"prompt":"The previous format is still supported."}`, 202)
	request(http.MethodPost, path(original, "follow-up"), `{"prompt":"Duplicate"}`, 409)
	request(http.MethodPost, path(original, "publish"), "", 409)
	if page := request(http.MethodGet, detail, "", 200); !strings.Contains(page, "Follow-up queued") {
		t.Fatal("follow-up queue status is missing")
	}

	cfg.ReviewTool = "AGENT"
	revised, input := runReview(`{"text":"{\"action\":\"approve_without_comment\"}","stopReason":"end_turn","modelUsage":{"grok-test":{}},"usage":{"total_tokens":50103,"input_tokens":7210},"total_cost_usd":0.018}`)
	checkPage("Grok review", "grok-test", "50,103 tokens", "Est. $0.02", "claude-test")
	for _, text := range []string{"reviewed-head", "Compatibility concern", "Check older readers", "The previous format is still supported."} {
		if !strings.Contains(input, text) {
			t.Errorf("follow-up input missing %q", text)
		}
	}
	if revised.ID == original.ID || revised.Outcome != db.ReviewOutcomeApproveWithoutComments {
		t.Fatalf("revised review = %+v", revised)
	}
	request(http.MethodPost, path(original, "publish"), "", 409)
	request(http.MethodPost, path(revised, "follow-up"), `{"prompt":"Check the restart behavior too."}`, 202)
	cfg.ReviewTool = "CODEX"
	cfg.CodexModel = "codex-test"
	final, input := runReview(`{"type":"thread.started","thread_id":"test-session"}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"action\":\"request_changes\",\"summary\":\"Restart loses settings.\"}"}}
{"type":"turn.completed","usage":{"input_tokens":1500,"output_tokens":24}}`)
	checkPage("codex resume test-session", "codex-test", "1,524 tokens", "grok-test", "claude-test")
	for _, text := range []string{"The previous format is still supported.", db.ReviewOutcomeApproveWithoutComments, "Check the restart behavior too."} {
		if !strings.Contains(input, text) {
			t.Errorf("second follow-up input missing %q", text)
		}
	}
	if wakeups != 2 || len(gh.submissions) != 0 {
		t.Fatalf("wakeups = %d, GitHub submissions = %d before manual publication", wakeups, len(gh.submissions))
	}
	request(http.MethodPost, path(final, "follow-up"), `{"prompt":"Try one last check."}`, 202)
	failed, _ := runReview(`invalid output`)
	if failed.Outcome != db.ReviewOutcomeToolFailed {
		t.Fatalf("failed follow-up outcome = %s", failed.Outcome)
	}
	gh.head = "new-head"
	request(http.MethodPost, path(final, "publish"), "", 409)
	gh.head = "reviewed-head"
	request(http.MethodPost, path(final, "publish"), "", 200)
	if len(gh.submissions) != 1 || gh.submissions[0].Outcome != db.ReviewOutcomeChangesRequested ||
		gh.submissions[0].CommitID != "reviewed-head" || gh.submissions[0].Body != "Restart loses settings." {
		t.Fatalf("GitHub submissions = %+v", gh.submissions)
	}
}
