package cliagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// PiDriver drives `pi -p --mode json`.
//
// Verified output shape (pi 1.4.x):
//
//	{"type":"session","id":"..."}
//	{"type":"agent_start"} / {"type":"turn_start"}
//	{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"..."}],
//	                              "usage":{"input":5178,"output":2,"cacheRead":59520,...,
//	                                       "cost":{"total":0}}}}
//	{"type":"agent_end",...} / {"type":"agent_settled","aborted":false}
//
// The final assistant text lives in the last turn_end; usage is on the same
// message. Everything else is progress noise we deliberately ignore.
type PiDriver struct {
	// Tools is the --tools allowlist. The codegen loop needs write access, so
	// the default keeps fs/bash/edit tools pi exposes.
	Tools []string
	// ExtraArgs is appended verbatim (e.g. --thinking high).
	ExtraArgs []string
	// NoSession disables pi's session persistence (default true for one-shot runs).
	PersistSession bool
}

// Name implements Driver.
func (PiDriver) Name() string { return "pi" }

// Run implements Driver.
func (d PiDriver) Run(ctx context.Context, bin string, req TurnRequest) (*Turn, error) {
	argv := []string{"-p", "--mode", "json"}
	if !d.PersistSession {
		argv = append(argv, "--no-session")
	}
	if len(d.Tools) > 0 {
		argv = append(argv, "-t", strings.Join(d.Tools, ","))
	}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	if req.System != "" {
		argv = append(argv, "--append-system-prompt", req.System)
	}
	if req.Session != "" {
		argv = append(argv, "--session", req.Session)
	}
	argv = append(argv, d.ExtraArgs...)
	// Prompt goes on stdin: --- a 60KB compiler log as an argv entry would blow
	// the ARG_MAX limit on some systems.
	turn, err := runPiJSON(ctx, bin, argv, req.Workdir, req.Prompt)
	if err != nil {
		return nil, err
	}
	return turn, nil
}

func runPiJSON(ctx context.Context, bin string, argv []string, workdir, prompt string) (*Turn, error) {
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = workdir
	cmd.Stdin = strings.NewReader(prompt)
	// --mode json prints JSON per line; without this the prompt echo would race.
	cmd.Env = os.Environ()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	turn := &Turn{}
	var lastText string
	var sawAssistant bool

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Aborted bool   `json:"aborted"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Usage   struct {
					Input     int `json:"input"`
					Output    int `json:"output"`
					CacheRead int `json:"cacheRead"`
					Total     int `json:"totalTokens"`
					Cost      struct {
						Total float64 `json:"total"`
					} `json:"cost"`
				} `json:"usage"`
				Error string `json:"error"`
			} `json:"message"`
			SessionID string `json:"id"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			continue // unknown line: pi adds event types over time
		}

		switch ev.Type {
		case "session":
			turn.SessionID = ev.SessionID
		case "turn_end":
			if ev.Message.Role != "assistant" {
				continue
			}
			text := extractPiText(ev.Message.Content)
			if text != "" {
				lastText = text
				sawAssistant = true
			}
			// Usage is PER TURN, not cumulative (verified against pi 1.4.x:
			// each turn reports its own small input/output plus the shared
			// cacheRead). Summing is the only correct thing to do here —
			// keeping the last turn silently under-reports cost by ~10x.
			turn.Usage = turn.Usage.Add(model.Usage{
				InputTokens:     ev.Message.Usage.Input,
				OutputTokens:    ev.Message.Usage.Output,
				CacheReadTokens: ev.Message.Usage.CacheRead,
				TotalTokens:     ev.Message.Usage.Total,
			})
			turn.CostUSD += ev.Message.Usage.Cost.Total
		case "agent_settled":
			if ev.Aborted {
				return nil, core.AbortError("pi")
			}
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if scanErr != nil {
		return nil, fmt.Errorf("read pi output: %w", scanErr)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("pi failed: %s", lastLines(usefulStderr(stderr.String()), 8))
	}
	if !sawAssistant {
		return nil, fmt.Errorf("pi produced no assistant message (stderr: %s)", lastLines(stderr.String(), 5))
	}
	turn.Text = lastText
	return turn, nil
}

// usefulStderr drops startup noise (extension warnings, deprecation notices) so
// the caller sees the actionable line. The codegen loop echoes this text back to
// the model, so a wall of warnings is actively harmful: it hides the real error.
func usefulStderr(raw string) string {
	var kept []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Warning:") || strings.HasPrefix(trimmed, "WARN ") {
			continue
		}
		kept = append(kept, trimmed)
	}
	if len(kept) == 0 {
		return strings.TrimSpace(raw)
	}
	return strings.Join(kept, "\n")
}

// extractPiText pulls plain text from pi's content-parts array.
func extractPiText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		// Older/newer pi may emit a plain string.
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// CodeBuddy driver
// ---------------------------------------------------------------------------

// CodeBuddyDriver drives Tencent's CodeBuddy CLI.
//
// CodeBuddy's non-interactive mode mirrors Claude Code's ("-p --output-format
// stream-json"), so the parser reads Claude-style `assistant` events. Adjust
// EventType/TextPath here if your installed build differs — everything else in
// the loop is driver-agnostic.
type CodeBuddyDriver struct {
	ExtraArgs []string
	// OutputFormat defaults to "stream-json".
	OutputFormat string
}

// Name implements Driver.
func (CodeBuddyDriver) Name() string { return "codebuddy" }

// Run implements Driver.
func (d CodeBuddyDriver) Run(ctx context.Context, bin string, req TurnRequest) (*Turn, error) {
	format := d.OutputFormat
	if format == "" {
		format = "stream-json"
	}
	argv := []string{"-p", "--output-format", format}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	if req.System != "" {
		argv = append(argv, "--append-system-prompt", req.System)
	}
	if req.Session != "" {
		argv = append(argv, "--resume", req.Session)
	}
	argv = append(argv, d.ExtraArgs...)

	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = req.Workdir
	cmd.Stdin = strings.NewReader(req.Prompt)
	cmd.Env = os.Environ()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	turn := &Turn{}
	var lastText string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			SessionID string `json:"session_id"`
			IsError   bool   `json:"is_error"`
			Result    string `json:"result"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Usage   struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.SessionID != "" {
			turn.SessionID = ev.SessionID
		}
		switch ev.Type {
		case "assistant":
			if text := extractClaudeText(ev.Message.Content); text != "" {
				lastText = text
			}
			turn.Usage = turn.Usage.Add(model.Usage{
				InputTokens:  ev.Message.Usage.InputTokens,
				OutputTokens: ev.Message.Usage.OutputTokens,
				TotalTokens:  ev.Message.Usage.InputTokens + ev.Message.Usage.OutputTokens,
			})
		case "result":
			if ev.IsError {
				return nil, fmt.Errorf("codebuddy reported an error: %s", strings.TrimSpace(ev.Result))
			}
			if ev.Result != "" {
				lastText = ev.Result
			}
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if scanErr != nil {
		return nil, fmt.Errorf("read codebuddy output: %w", scanErr)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("codebuddy failed: %s", lastLines(usefulStderr(stderr.String()), 8))
	}
	if lastText == "" {
		return nil, fmt.Errorf("codebuddy produced no assistant text")
	}
	turn.Text = lastText
	return turn, nil
}

func extractClaudeText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
