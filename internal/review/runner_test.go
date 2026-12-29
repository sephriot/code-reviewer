package review

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sephriot/code-reviewer/internal/config"
	"github.com/sephriot/code-reviewer/internal/db"
)

func TestMapActionToOutcomePreservesRequestChanges(t *testing.T) {
	if got := mapActionToOutcome("request_changes"); got != db.ReviewOutcomeChangesRequested {
		t.Fatalf("outcome = %q, want %q", got, db.ReviewOutcomeChangesRequested)
	}
}

func TestReadClaudeStreamJSON(t *testing.T) {
	oldWriter := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	input := strings.Join([]string{
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"checking"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"{\"action\":\"approve_without_comment\"}"}}}`,
		`{"type":"result","result":"{\"action\":\"approve_without_comment\"}","usage":{"input_tokens":100},"modelUsage":{"b":{"inputTokens":100,"cacheReadInputTokens":200},"a":{"outputTokens":15}}}`,
	}, "\n")

	usage := db.ReviewUsage{Tool: "Claude"}
	got, err := (&Runner{cfg: &config.Config{ShowThinking: true}}).readClaudeStreamJSON(strings.NewReader(input), &usage)
	if usage.Tokens != 315 || usage.Model != "a, b" {
		t.Fatalf("usage = %+v", usage)
	}
	if err != nil {
		t.Fatalf("readClaudeStreamJSON() error = %v", err)
	}
	if want := `{"action":"approve_without_comment"}`; got != want {
		t.Fatalf("readClaudeStreamJSON() = %q, want %q", got, want)
	}
}

func TestRunCodexReview(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(name, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(name, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("codex", `#!/bin/sh
set -e
printf '%s\n' "$@" > args
cat > input
cat stream
`, 0700)
	write("prompt", "Review the diff", 0600)

	logFile, err := os.Create("log")
	if err != nil {
		t.Fatal(err)
	}
	oldWriter := log.Writer()
	log.SetOutput(logFile)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		_ = logFile.Close()
	})

	runner := NewRunner(&config.Config{
		ReviewTool: "CODEX", CodexModel: "test-model", ShowThinking: true, ReviewTimeout: 5 * time.Second,
	})
	pr := db.PullRequest{ID: 1, Repo: "org/repo", PRNumber: 15, CommitSHA: "test-head"}
	followUp := &followUpContext{Prompt: "Recheck the previous finding"}
	const threadID = "9a7dfafb-92c7-41e7-9e45-37831255d7d1"
	stream := `{"type":"thread.started","thread_id":"` + threadID + `"}
{"type":"item.completed","item":{"type":"agent_message","text":"Checking the diff."}}
{"type":"item.completed","item":{"type":"reasoning","text":"Checking the changed caller."}}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"action\":\"request_changes\",\"summary\":\"Fix the caller.\",\"comments\":[{\"file\":\"main.go\",\"line\":42,\"message\":\"Check the return value.\"}]}"}}
`
	write("stream", stream+`{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":250,"output_tokens":30,"reasoning_output_tokens":10}}`, 0600)
	result, err := runner.runReview(context.Background(), pr, "prompt", followUp)
	if err != nil {
		t.Fatal(err)
	}
	if result.Review.Outcome != db.ReviewOutcomeChangesRequested || result.Review.GeneralComment != "Fix the caller." {
		t.Fatalf("unexpected review: %+v", result.Review)
	}
	if u := result.Review.Usage; u.Tool != "Codex" || u.Model != "test-model" || u.Tokens != 530 || u.DurationMS <= 0 || u.CostUSD != nil {
		t.Fatalf("usage = %+v", u)
	}
	if got := result.Review.CodexThreadID; got != threadID {
		t.Fatalf("Codex thread ID = %q, want %q", got, threadID)
	}
	if want := (ToolComment{File: "main.go", Line: 42, Message: "Check the return value."}); len(result.Comments) != 1 || result.Comments[0] != want {
		t.Fatalf("comments = %#v, want %#v", result.Comments, want)
	}
	args, err := os.ReadFile("args")
	if err != nil {
		t.Fatal(err)
	}
	if want := "exec\n--json\n--skip-git-repo-check\n--model\ntest-model\n-\n"; string(args) != want {
		t.Fatalf("args = %q, want %q", args, want)
	}
	input, err := os.ReadFile("input")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://github.com/org/repo/pull/15", "Review the diff", followUp.Prompt, outputFormatPrompt} {
		if !strings.Contains(string(input), want) {
			t.Errorf("Codex prompt missing %q", want)
		}
	}
	logs, err := os.ReadFile("log")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logs), "codex thinking: Checking the changed caller.") {
		t.Errorf("Codex reasoning summary missing from logs: %s", logs)
	}

	write("stream", stream+`{"type":"turn.failed","error":{"message":"GitHub access denied"}}`, 0600)
	if _, err := runner.runReview(context.Background(), pr, "prompt", nil); err == nil || !strings.Contains(err.Error(), "GitHub access denied") {
		t.Fatalf("failed Codex turn returned %v", err)
	}
}

func TestReadAgentStreamJSON(t *testing.T) {
	oldWriter := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"reviewing"}]}}`,
		`{"type":"result","result":"{\"action\":\"requires_human_review\"}"}`,
	}, "\n")

	got, err := readAgentStreamJSON(strings.NewReader(input), &db.ReviewUsage{})
	if err != nil {
		t.Fatalf("readAgentStreamJSON() error = %v", err)
	}
	if want := `{"action":"requires_human_review"}`; got != want {
		t.Fatalf("readAgentStreamJSON() = %q, want %q", got, want)
	}
}

func TestGrokStreamingUsage(t *testing.T) {
	input := `{"type":"text","data":"review "}
{"type":"text","data":"complete"}
{"type":"end","stopReason":"EndTurn","modelUsage":{"grok-test":{}},"usage":{"total_tokens":350},"total_cost_usd":0.012}`
	var usage db.ReviewUsage
	got, err := readAgentStreamJSON(strings.NewReader(input), &usage)
	if err != nil || got != "review complete" || usage.Model != "grok-test" || usage.Tokens != 350 || usage.CostUSD == nil || *usage.CostUSD != 0.012 {
		t.Fatalf("output=%q usage=%+v err=%v", got, usage, err)
	}
}

func TestUnwrapAgentOutput(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "result envelope",
			input: `{"type":"result","result":"{\"action\":\"approve_without_comment\"}"}`,
			want:  `{"action":"approve_without_comment"}`,
		},
		{
			name:  "plain output",
			input: `{"action":"approve_without_comment"}`,
			want:  `{"action":"approve_without_comment"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unwrapAgentOutput(tt.input); got != tt.want {
				t.Fatalf("unwrapAgentOutput() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAgentArgs(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
		want []string
	}{
		{
			name: "Grok streaming command",
			cfg:  &config.Config{ReviewTool: "GROK", ShowThinking: true},
			want: []string{"grok", "-p", "-", "--output-format", "streaming-json"},
		}, {
			name: "default headless command",
			cfg:  &config.Config{},
			want: []string{"agent", "--print", "--output-format", "json", "--trust"},
		},
		{
			name: "streaming command omits partial output",
			cfg:  &config.Config{ShowThinking: true},
			want: []string{"agent", "--print", "--output-format", "stream-json", "--trust"},
		},
		{
			name: "custom permissions are preserved",
			cfg: &config.Config{
				ReviewAgentArgv: []string{"agent", "--print", "--output-format", "json", "--trust", "--force"},
			},
			want: []string{"agent", "--print", "--output-format", "json", "--trust", "--force"},
		},
		{
			name: "custom permissions work with streaming",
			cfg: &config.Config{
				ShowThinking:    true,
				ReviewAgentArgv: []string{"agent", "--print", "--output-format", "json", "--trust", "--yolo", "--stream-partial-output"},
			},
			want: []string{"agent", "--print", "--output-format", "stream-json", "--trust", "--yolo"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := (&Runner{cfg: tt.cfg}).agentArgs()
			if strings.Join(got, "\x00") != strings.Join(tt.want, "\x00") {
				t.Fatalf("agentArgs() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestIsAgentToolEvent(t *testing.T) {
	for _, eventType := range []string{"tool_call", "tool_result", "tool_use", "tool_use_result"} {
		if !isAgentToolEvent(eventType) {
			t.Errorf("isAgentToolEvent(%q) = false, want true", eventType)
		}
	}
	if isAgentToolEvent("assistant") {
		t.Error("isAgentToolEvent(assistant) = true, want false")
	}
}

func TestReadAgentStreamJSONKeepsAssistantOutputAndHidesToolCalls(t *testing.T) {
	var logs bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"review output"}]}}`,
		`{"type":"tool_call","tool_call":{"name":"Shell","command":"bash secret-command"}}`,
		`{"type":"result","result":"{\"action\":\"approve_without_comment\"}"}`,
	}, "\n")

	if _, err := readAgentStreamJSON(strings.NewReader(input), &db.ReviewUsage{}); err != nil {
		t.Fatalf("readAgentStreamJSON() error = %v", err)
	}
	if !strings.Contains(logs.String(), "review output") {
		t.Fatalf("assistant output missing from logs: %s", logs.String())
	}
	if strings.Contains(logs.String(), "secret-command") {
		t.Fatalf("tool call leaked into logs: %s", logs.String())
	}
}

func TestReadAgentStreamJSONErrorsWithoutResult(t *testing.T) {
	oldWriter := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"halfway through"}]}}`,
		`{"type":"connection","subtype":"reconnecting","attempt":2,"endpoint_url":"https://agentn.example/"}`,
		`{"type":"retry","subtype":"starting","attempt":2,"is_resume":true}`,
		`{"type":"connection","subtype":"reconnected"}`,
	}, "\n")

	got, err := readAgentStreamJSON(strings.NewReader(input), &db.ReviewUsage{})
	if err == nil {
		t.Fatalf("readAgentStreamJSON() error = nil, got %q", got)
	}
	msg := err.Error()
	if strings.Contains(msg, `"type":"connection"`) || strings.Contains(msg, "endpoint_url") {
		t.Fatalf("error embeds raw stream dump: %s", msg)
	}
	if !strings.Contains(msg, "stream ended without a result event") {
		t.Fatalf("error missing missing-result cause: %s", msg)
	}
	if !strings.Contains(msg, "2 reconnect") {
		t.Fatalf("error missing reconnect count: %s", msg)
	}
	if !strings.Contains(msg, "halfway through") {
		t.Fatalf("error missing last progress: %s", msg)
	}
	if len(msg) > 500 {
		t.Fatalf("error too long (%d bytes): %s", len(msg), msg)
	}
}

func TestReadAgentStreamJSONErrorsWithoutResultNoReconnect(t *testing.T) {
	oldWriter := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(oldWriter) })

	input := `{"type":"assistant","message":{"content":[{"type":"text","text":"started"}]}}`
	_, err := readAgentStreamJSON(strings.NewReader(input), &db.ReviewUsage{})
	if err == nil {
		t.Fatal("readAgentStreamJSON() error = nil, want error")
	}
	msg := err.Error()
	if msg != "stream ended without a result event. Last progress: started" {
		t.Fatalf("readAgentStreamJSON() error = %q", msg)
	}
}

func TestFormatAgentExecutionFailureKeepsShortOutput(t *testing.T) {
	err := formatAgentExecutionFailure(fmt.Errorf("exit status 1"), `{"action":"approve_without_comment"}`)
	want := "agent execution: exit status 1\noutput: {\"action\":\"approve_without_comment\"}"
	if err.Error() != want {
		t.Fatalf("formatAgentExecutionFailure() = %q, want %q", err.Error(), want)
	}
}

func TestFormatAgentExecutionFailureSummarizesStreamDump(t *testing.T) {
	dump := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Verified the race against reconcileWorkerState"}]}}`,
		`{"type":"connection","subtype":"reconnecting","attempt":3,"endpoint_url":"https://agentn.global.api5.cursor.sh"}`,
		`{"type":"retry","subtype":"resuming","attempt":3}`,
	}, "\n")
	// Make it clearly large like production dumps.
	dump = dump + "\n" + strings.Repeat(`{"type":"thinking","subtype":"delta","text":"x"}`+"\n", 50)

	err := formatAgentExecutionFailure(fmt.Errorf("exit status 1"), dump)
	msg := err.Error()
	if strings.Contains(msg, `"type":"thinking"`) || strings.Contains(msg, "endpoint_url") {
		t.Fatalf("error embeds raw stream dump: %s", msg)
	}
	if !strings.Contains(msg, "agent execution: exit status 1") {
		t.Fatalf("missing exec prefix: %s", msg)
	}
	if !strings.Contains(msg, "3 reconnect") {
		t.Fatalf("missing reconnect summary: %s", msg)
	}
	if !strings.Contains(msg, "Verified the race") {
		t.Fatalf("missing last progress: %s", msg)
	}
	if len(msg) > 500 {
		t.Fatalf("error too long (%d bytes): %s", len(msg), msg)
	}
}
