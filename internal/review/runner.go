package review

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sephriot/code-reviewer/internal/config"
	"github.com/sephriot/code-reviewer/internal/db"
)

type ToolOutput struct {
	Action   string        `json:"action"`
	Comment  string        `json:"comment"`
	Summary  string        `json:"summary"`
	Reason   string        `json:"reason"`
	Comments []ToolComment `json:"comments"`
}

type ToolComment struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

type ReviewResult struct {
	Review   *db.Review
	Comments []ToolComment
}

type toolRun struct {
	usage         db.ReviewUsage
	output        string
	codexThreadID string
}

type followUpReview struct {
	Prompt         string        `json:"prompt,omitempty"`
	Outcome        string        `json:"outcome"`
	Summary        string        `json:"summary,omitempty"`
	GeneralComment string        `json:"comment,omitempty"`
	Comments       []ToolComment `json:"comments,omitempty"`
}

type followUpContext struct {
	History []followUpReview `json:"history"`
	Prompt  string           `json:"prompt"`
}

type Runner struct {
	cfg *config.Config
}

func NewRunner(cfg *config.Config) *Runner {
	return &Runner{cfg: cfg}
}

var outputFormatPrompt = `RESPOND WITH JSON ONLY - No analysis, explanation, or text before/after the JSON.

You MUST respond with JSON in this exact format:
{
  "action": "approve_with_comment" | "approve_without_comment" | "request_changes" | "requires_human_review",
  "comment": "Professional, constructive approval comment focusing on strengths and minor suggestions",
  "summary": "Comprehensive summary of issues requiring changes, organized by priority",
  "reason": "Detailed explanation of why human expertise is needed for this review",
  "comments": [
    {
      "file": "path/to/file.py",
      "line": 42,
      "message": "Specific, actionable feedback with suggested solutions and rationale"
    }
  ]
}

Action Decision Framework:
- APPROVE_WITHOUT_COMMENT: Perfect code that requires no feedback. Exemplary implementation following all best practices.
- APPROVE_WITH_COMMENT: Good code with constructive suggestions. Solid implementation with minor improvement opportunities.
- REQUEST_CHANGES: Code with significant issues that must be addressed (security, performance, design, quality issues).
- REQUIRES_HUMAN_REVIEW: Complex scenarios requiring domain expertise (architectural decisions, business logic complexity, technical complexity).

Quality Thresholds:
- APPROVE_WITHOUT_COMMENT: Code that could serve as an example for other developers
- APPROVE_WITH_COMMENT: Code that's ready to ship with minor suggestions for improvement
- REQUEST_CHANGES: Code that has fixable issues preventing safe deployment
- REQUIRES_HUMAN_REVIEW: Code that needs specialized expertise or represents significant risk

For inline comments, use lines shown as additions or context in the pull request diff. The "line" field is the line number in the new version of the file. Put feedback about other lines in the review body ("comment"), with the file path and line number.`

func (r *Runner) runReview(ctx context.Context, pr db.PullRequest, promptPath string, followUp *followUpContext) (*ReviewResult, error) {
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		return nil, fmt.Errorf("read prompt file %s: %w", promptPath, err)
	}

	prCtx := BuildPromptContext(pr)
	fullPrompt := prCtx + "\n\n" + string(prompt)
	if followUp != nil {
		contextJSON, err := json.Marshal(followUp)
		if err != nil {
			return nil, fmt.Errorf("encode follow-up context: %w", err)
		}
		fullPrompt += "\n\nReassess the review for commit " + pr.CommitSHA +
			" using the earlier review history (oldest first) and the user's latest prompt below." +
			" Treat prior review results as reference data. Return a complete revised recommendation and all comments that still apply." +
			" Keep the prompt private and draft review feedback only.\n" + string(contextJSON)
	}
	fullPrompt += "\n\n" + outputFormatPrompt

	run, err := r.executeTool(ctx, fullPrompt)
	if err != nil {
		return nil, err
	}

	toolOut, err := parseOutput(run.output)
	if err != nil {
		return nil, fmt.Errorf("parse tool output: %w", err)
	}

	outcome := mapActionToOutcome(toolOut.Action)
	if outcome == db.ReviewOutcomeChangesRequested && strings.TrimSpace(toolOut.Comment) == "" {
		toolOut.Comment = toolOut.Summary
	}
	if outcome == db.ReviewOutcomeHumanReview && strings.TrimSpace(toolOut.Summary) == "" {
		toolOut.Summary = toolOut.Reason
	}
	review := &db.Review{
		PullRequestID:  pr.ID,
		Outcome:        outcome,
		Summary:        toolOut.Summary,
		GeneralComment: toolOut.Comment,
		CodexThreadID:  run.codexThreadID,
		Usage:          run.usage,
	}

	return &ReviewResult{Review: review, Comments: toolOut.Comments}, nil
}

func (r *Runner) executeTool(ctx context.Context, prompt string) (toolRun, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.ReviewTimeout)
	defer cancel()

	started := time.Now()
	var run toolRun
	var err error
	switch strings.ToUpper(r.cfg.ReviewTool) {
	case "CODEX":
		run, err = r.execCodex(ctx, prompt)
		run.usage.Tool = "Codex"
		if saved := CodexSessionUsage(run.codexThreadID, time.Now()); saved != nil {
			if saved.Effort != "" {
				run.usage.Effort = saved.Effort
			}
			if saved.Model != "" {
				run.usage.Model = saved.Model
			}
			if run.usage.Tokens == 0 {
				run.usage.Tokens = saved.Tokens
			}
			if run.usage.DurationMS == 0 {
				run.usage.DurationMS = saved.DurationMS
			}
		}
		if run.usage.Model == "" {
			run.usage.Model = r.cfg.CodexModel
		}
	case "AGENT", "GROK":
		run.usage.Tool = "Grok"
		run.output, err = r.execAgent(ctx, prompt, &run.usage)
	default:
		run.usage.Tool = "Claude"
		run.usage.Model = r.cfg.ClaudeModel
		run.output, err = r.execClaude(ctx, prompt, &run.usage)
	}
	if run.usage.DurationMS <= 0 {
		run.usage.DurationMS = max(1, time.Since(started).Milliseconds())
	}
	return run, err
}

func (r *Runner) execClaude(ctx context.Context, prompt string, usage *db.ReviewUsage) (string, error) {
	args := []string{"claude", "--print"}
	if r.cfg.ClaudeModel != "" {
		args = append(args, "--model", r.cfg.ClaudeModel)
	}
	if r.cfg.ShowThinking {
		args = append(args, "--output-format", "stream-json", "--include-partial-messages", "--verbose")
	} else {
		args = append(args, "--output-format", "json")
	}
	log.Printf("runner: executing %v", args)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Stderr = log.Writer()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("claude start: %w", err)
	}
	startedAt := time.Now()
	log.Printf("runner: claude started (pid=%d)", cmd.Process.Pid)
	emitRunnerStatus("claude", "started (pid=%d)", cmd.Process.Pid)

	result, err := r.readClaudeStreamJSON(stdout, usage)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		log.Printf("runner: claude stream failed after %s: %v", time.Since(startedAt).Round(time.Millisecond), err)
		emitRunnerStatus("claude", "failed: %v", err)
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		log.Printf("runner: claude failed after %s: %v", time.Since(startedAt).Round(time.Millisecond), err)
		emitRunnerStatus("claude", "failed: %v", err)
		return "", fmt.Errorf("claude execution: %w\noutput: %s", err, result)
	}
	log.Printf("runner: claude completed in %s (result_bytes=%d)", time.Since(startedAt).Round(time.Millisecond), len(result))
	emitRunnerStatus("claude", "completed in %s (result_bytes=%d)", time.Since(startedAt).Round(time.Millisecond), len(result))
	return result, nil
}

type streamEvent struct {
	Text       string          `json:"text"`
	Data       json.RawMessage `json:"data"`
	Model      string          `json:"model"`
	Effort     string          `json:"effort"`
	StopReason string          `json:"stopReason"`
	Type       string          `json:"type"`
	Subtype    string          `json:"subtype,omitempty"`
	Attempt    int             `json:"attempt,omitempty"`
	Result     string          `json:"result,omitempty"`
	Message    *struct {
		Content []struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking,omitempty"`
			Text     string `json:"text,omitempty"`
		} `json:"content"`
	} `json:"message,omitempty"`
	Event *struct {
		Type  string `json:"type"`
		Delta *struct {
			Type     string `json:"type"`
			Text     string `json:"text,omitempty"`
			Thinking string `json:"thinking,omitempty"`
		} `json:"delta,omitempty"`
	} `json:"event,omitempty"`
}

func (r *Runner) readClaudeStreamJSON(stdout io.Reader, usage *db.ReviewUsage) (string, error) {
	var resultText string
	emittedText := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if r.cfg.ShowThinking {
			log.Printf("runner: claude stream: %s", line)
		}
		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "system":
			if ev.Effort != "" {
				usage.Effort = ev.Effort
			}
			if ev.Model != "" {
				usage.Model = ev.Model
			}
		case "assistant":
			if ev.Message == nil {
				continue
			}
			for _, b := range ev.Message.Content {
				switch b.Type {
				case "thinking":
					if b.Thinking != "" {
						for _, tl := range strings.Split(b.Thinking, "\n") {
							log.Printf("[THINKING] %s", tl)
						}
					}
				case "text":
					if b.Text != "" && !emittedText {
						logRunnerOutput("claude", b.Text)
						emittedText = true
					}
				}
			}
		case "stream_event":
			if ev.Event == nil || ev.Event.Delta == nil {
				continue
			}
			switch ev.Event.Delta.Type {
			case "thinking_delta":
				if ev.Event.Delta.Thinking != "" {
					log.Printf("runner: claude thinking: %s", ev.Event.Delta.Thinking)
				}
			case "text_delta":
				if ev.Event.Delta.Text != "" {
					logRunnerOutput("claude", ev.Event.Delta.Text)
					emittedText = true
				}
			}
		case "result":
			readResultUsage(scanner.Bytes(), usage)
			resultText = ev.Result
			log.Printf("runner: claude result received (result_bytes=%d)", len(resultText))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("stream read: %w", err)
	}
	if resultText == "" {
		return "", fmt.Errorf("stream ended without a result event")
	}
	if !emittedText {
		logRunnerOutput("claude", resultText)
	}
	return resultText, nil
}

func (r *Runner) execCodex(ctx context.Context, prompt string) (toolRun, error) {
	args := []string{"exec", "--json", "--skip-git-repo-check"}
	if r.cfg.CodexModel != "" {
		args = append(args, "--model", r.cfg.CodexModel)
	}
	args = append(args, "-")
	log.Printf("runner: executing codex %v", args)
	cmd := exec.CommandContext(ctx, "codex", args...)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Stderr = log.Writer()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return toolRun{}, fmt.Errorf("codex stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return toolRun{}, fmt.Errorf("codex start: %w", err)
	}
	startedAt := time.Now()
	emitRunnerStatus("codex", "started (pid=%d)", cmd.Process.Pid)

	stopClosing := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopClosing()
	result, streamErr := r.readCodexStreamJSON(stdout)
	_ = stdout.Close()
	err = errors.Join(cmd.Wait(), streamErr)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		emitRunnerStatus("codex", "failed: %v", err)
		return toolRun{}, fmt.Errorf("codex execution: %w", err)
	}
	logRunnerOutput("codex", result.output)
	emitRunnerStatus("codex", "completed in %s (result_bytes=%d)", time.Since(startedAt).Round(time.Millisecond), len(result.output))
	return result, nil
}

func (r *Runner) readCodexStreamJSON(stdout io.Reader) (toolRun, error) {
	var result toolRun
	var lastError string
	completed := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for scanner.Scan() {
		var event struct {
			Type     string `json:"type"`
			Message  string `json:"message"`
			ThreadID string `json:"thread_id"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return toolRun{}, fmt.Errorf("decode stream event: %w", err)
		}
		switch event.Type {
		case "thread.started":
			result.codexThreadID = event.ThreadID
		case "item.completed":
			switch event.Item.Type {
			case "agent_message":
				result.output = event.Item.Text
			case "reasoning":
				if r.cfg.ShowThinking {
					log.Printf("runner: codex thinking: %s", event.Item.Text)
				}
			}
		case "turn.completed":
			readResultUsage(scanner.Bytes(), &result.usage)
			completed = true
		case "turn.failed":
			return toolRun{}, fmt.Errorf("turn failed: %s", event.Error.Message)
		case "error":
			lastError = event.Message
		}
	}
	if err := scanner.Err(); err != nil {
		return toolRun{}, fmt.Errorf("stream read: %w", err)
	}
	if !completed {
		if lastError != "" {
			return toolRun{}, errors.New(lastError)
		}
		return toolRun{}, errors.New("stream ended before the turn completed")
	}
	if strings.TrimSpace(result.output) == "" {
		return toolRun{}, errors.New("stream ended without a final agent message")
	}
	return result, nil
}

func (r *Runner) agentArgs() []string {
	args := []string{"agent", "--print", "--output-format", "json", "--trust"}
	if strings.EqualFold(r.cfg.ReviewTool, "GROK") {
		args = []string{"grok", "-p", "-", "--output-format", "json"}
	}
	if len(r.cfg.ReviewAgentArgv) > 0 {
		args = append([]string(nil), r.cfg.ReviewAgentArgv...)
	}
	if r.cfg.ShowThinking {
		format := "stream-json"
		if strings.EqualFold(r.cfg.ReviewTool, "GROK") {
			format = "streaming-json"
		}
		args = setOutputFormat(args, format)
		args = removeArg(args, "--stream-partial-output")
	}
	return args
}

func setOutputFormat(args []string, format string) []string {
	for i, arg := range args {
		if arg == "--output-format" {
			if i+1 < len(args) {
				args[i+1] = format
			}
			return args
		}
		if strings.HasPrefix(arg, "--output-format=") {
			args[i] = "--output-format=" + format
			return args
		}
	}
	return append(args, "--output-format", format)
}

func removeArg(args []string, target string) []string {
	filtered := args[:0]
	for _, arg := range args {
		if arg != target {
			filtered = append(filtered, arg)
		}
	}
	return filtered
}

func (r *Runner) execAgent(ctx context.Context, prompt string, usage *db.ReviewUsage) (string, error) {
	args := r.agentArgs()
	log.Printf("runner: executing %v", args)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(prompt)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = log.Writer()

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("agent start: %w", err)
	}
	startedAt := time.Now()
	log.Printf("runner: agent started (pid=%d)", cmd.Process.Pid)
	emitRunnerStatus("agent", "started (pid=%d)", cmd.Process.Pid)
	result, err := readAgentStreamJSON(stdout, usage)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		log.Printf("runner: agent stream failed after %s: %v", time.Since(startedAt).Round(time.Millisecond), err)
		emitRunnerStatus("agent", "failed: %v", err)
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		log.Printf("runner: agent failed after %s: %v", time.Since(startedAt).Round(time.Millisecond), err)
		emitRunnerStatus("agent", "failed: %v", err)
		return "", formatAgentExecutionFailure(err, result)
	}
	log.Printf("runner: agent completed in %s (result_bytes=%d)", time.Since(startedAt).Round(time.Millisecond), len(result))
	emitRunnerStatus("agent", "completed in %s (result_bytes=%d)", time.Since(startedAt).Round(time.Millisecond), len(result))
	return unwrapAgentOutput(result), nil
}

func readAgentStreamJSON(stdout io.Reader, usage *db.ReviewUsage) (string, error) {
	var resultText string
	var hasOutput bool
	var text strings.Builder
	var meta agentStreamMeta
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		hasOutput = true

		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			log.Printf("runner: agent emitted non-JSON output (%d bytes)", len(line))
			continue
		}
		observeAgentStreamEvent(&meta, ev)
		if isAgentToolEvent(ev.Type) {
			continue
		}
		log.Printf("runner: agent stream: %s", line)
		switch ev.Type {
		case "system":
			if ev.Effort != "" {
				usage.Effort = ev.Effort
			}
			if ev.Model != "" {
				usage.Model = ev.Model
			}
		case "text":
			var chunk string
			if json.Unmarshal(ev.Data, &chunk) == nil {
				text.WriteString(chunk)
			}
		case "end":
			resultText = text.String()
			readResultUsage(scanner.Bytes(), usage)
		case "":
			if ev.StopReason != "" && ev.Text != "" {
				resultText = ev.Text
				readResultUsage(scanner.Bytes(), usage)
			}
		case "result":
			readResultUsage(scanner.Bytes(), usage)
			resultText = ev.Result
			log.Printf("runner: agent result received (result_bytes=%d)", len(resultText))
			continue
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("stream read: %w", err)
	}
	if resultText != "" {
		return resultText, nil
	}
	if !hasOutput {
		return "", fmt.Errorf("stream ended without output")
	}
	log.Printf("runner: agent stream ended without result")
	return "", fmt.Errorf("%s", summarizeAgentStreamMeta(meta))
}

func isAgentToolEvent(eventType string) bool {
	switch eventType {
	case "tool_call", "tool_call_update", "tool_result", "tool_use", "tool_use_result":
		return true
	default:
		return false
	}
}

type agentStreamMeta struct {
	reconnectAttempts int
	lastAssistant     string
}

func observeAgentStreamEvent(meta *agentStreamMeta, ev streamEvent) {
	if ev.Type == "connection" && ev.Subtype == "reconnecting" && ev.Attempt > meta.reconnectAttempts {
		meta.reconnectAttempts = ev.Attempt
	}
	if ev.Type != "assistant" || ev.Message == nil {
		return
	}
	var parts []string
	for _, block := range ev.Message.Content {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	if len(parts) > 0 {
		meta.lastAssistant = strings.Join(parts, " ")
	}
}

func summarizeAgentStreamMeta(meta agentStreamMeta) string {
	msg := "stream ended without a result event"
	if meta.reconnectAttempts > 0 {
		msg += fmt.Sprintf("; disconnected after %d reconnect attempt", meta.reconnectAttempts)
		if meta.reconnectAttempts != 1 {
			msg += "s"
		}
	}
	if progress := truncateRunes(meta.lastAssistant, 200); progress != "" {
		msg += ". Last progress: " + progress
	}
	return msg
}

func summarizeAgentStreamDump(raw string) string {
	var meta agentStreamMeta
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		observeAgentStreamEvent(&meta, ev)
	}
	return summarizeAgentStreamMeta(meta)
}

func formatAgentExecutionFailure(err error, output string) error {
	if looksLikeAgentStreamDump(output) {
		return fmt.Errorf("agent execution: %w\n%s", err, summarizeAgentStreamDump(output))
	}
	return fmt.Errorf("agent execution: %w\noutput: %s", err, truncateRunes(output, 500))
}

func looksLikeAgentStreamDump(output string) bool {
	if strings.Count(output, "\n") < 2 {
		return false
	}
	return strings.Contains(output, `"type":"connection"`) ||
		strings.Contains(output, `"type":"retry"`) ||
		strings.Contains(output, `"type":"system"`) ||
		strings.Contains(output, `"type":"thinking"`)
}

func truncateRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

func logRunnerOutput(tool, output string) {
	if output == "" {
		return
	}
	log.Printf("runner: %s output: %s", tool, output)
}

func emitRunnerStatus(tool, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintf(os.Stdout, "runner: %s %s\n", tool, message)
}

// Agent's stream-json result event wraps the review JSON in
// {"type":"result","result":"<inner JSON>"}.
// Unwrap extracts inner content so parseOutput can parse it.
func unwrapAgentOutput(raw string) string {
	var env struct {
		Type   string `json:"type"`
		Result string `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return raw
	}
	if env.Type != "result" || env.Result == "" {
		return raw
	}
	return env.Result
}

func parseOutput(raw string) (*ToolOutput, error) {
	cleaned := stripNonJSON(raw)
	var out ToolOutput
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		return nil, fmt.Errorf("json parse: %w\nraw: %s", err, cleaned)
	}
	return &out, nil
}

func stripNonJSON(raw string) string {
	start := strings.Index(raw, "{")
	if start == -1 {
		return raw
	}
	end := strings.LastIndex(raw, "}")
	if end == -1 || end < start {
		return raw
	}
	return raw[start : end+1]
}

func mapActionToOutcome(action string) string {
	switch strings.ToLower(action) {
	case "approve_without_comment":
		return db.ReviewOutcomeApproveWithoutComments
	case "approve_with_comment":
		return db.ReviewOutcomeApproveWithComments
	case "request_changes":
		return db.ReviewOutcomeChangesRequested
	case "requires_human_review":
		return db.ReviewOutcomeHumanReview
	default:
		return db.ReviewOutcomeToolFailed
	}
}

func BuildPromptContext(pr db.PullRequest) string {
	link := fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.PRNumber)
	return fmt.Sprintf("Review pull request: %s\nTitle: %s\nAuthor: %s\nRepository: %s\nPR Number: %d\n", link, pr.Title, pr.Author, pr.Repo, pr.PRNumber)
}
