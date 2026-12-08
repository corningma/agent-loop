package cliagent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// ---------------------------------------------------------------------------
// 为什么用假脚本而不是真的 pi：
//
//   一次真实的 pi 调用要 2–3 分钟并且花钱，不适合进 CI。
//   driver 的全部风险在「解析别人的 JSON」和「argv/stdin 拼对没」，
//   这两件事都能用固定输出 + 假可执行文件确定性地测到。
//   （真机联调另有一条 README 里写的手动命令。）
// ---------------------------------------------------------------------------

// fakeBin writes an executable whose stdout/stderr/exit code we control.
func fakeBin(t *testing.T, stdout, stderr string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fakecli")
	script := "#!/bin/sh\n"
	if stderr != "" {
		script += "cat >&2 <<'STDERR_EOF'\n" + stderr + "\nSTDERR_EOF\n"
	}
	if stdout != "" {
		script += "cat <<'STDOUT_EOF'\n" + stdout + "\nSTDOUT_EOF\n"
	}
	if exitCode != 0 {
		script += "exit " + string(rune('0'+exitCode)) + "\n"
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// argvRecorder writes an executable that dumps its argv and stdin to files so
// the test can assert on the exact command line.
func argvRecorder(t *testing.T, stdout string) (bin, argvFile, stdinFile string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "recorder")
	argvFile = filepath.Join(dir, "argv.txt")
	stdinFile = filepath.Join(dir, "stdin.txt")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + argvFile + "\n" +
		"cat > " + stdinFile + "\n" +
		"cat <<'OUT_EOF'\n" + stdout + "\nOUT_EOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argvFile, stdinFile
}

const piStream = `{"type":"session","version":3,"id":"01a1b4aa-sess","cwd":"/tmp"}
{"type":"agent_start"}
{"type":"message_start","message":{"role":"user","content":"hi"}}
{"type":"turn_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"}],"usage":{"input":100,"output":10,"cacheRead":5,"totalTokens":115,"cost":{"total":0.01}}}}
{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"first"}],"usage":{"input":200,"output":20,"cacheRead":50,"totalTokens":270,"cost":{"total":0.02}}}}
{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"final answer"}],"usage":{"input":300,"output":30,"cacheRead":500,"totalTokens":830,"cost":{"total":0.03}}}}
{"type":"agent_settled","aborted":false}`

// fakeCLIBackend is a driver-agnostic suite: it runs the REAL provider ->
// driver -> process -> parse path, but with a scripted binary, so we can assert
// on what a codegen round actually receives without a 3-minute pi run.
func TestProviderEndToEndWithScriptedCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	bin := fakeBin(t, piStream, "", 0)

	p := New("cli", config.ProviderCustom, config.Provider{}, Options{
		Binary: bin,
		// 关键：CLI 必须在目标仓库里跑，否则它会把文件写错地方。
		Workdir: t.TempDir(),
		Driver:  PiDriver{},
	})

	resp, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Model: config.Model{Model: "cli-default"},
		Messages: []model.Message{
			{Role: model.RoleSystem, Content: "you are a coder"},
			{Role: model.RoleUser, Content: "fix undefined: helper.StringPtr"},
		},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if resp.Content != "final answer" {
		t.Fatalf("content = %q", resp.Content)
	}
	if resp.FinishReason != model.FinishStop {
		t.Fatalf("finish reason = %s", resp.FinishReason)
	}
	if resp.Usage.InputTokens != 600 {
		t.Fatalf("usage not summed: %+v", resp.Usage)
	}
	if resp.ProviderID != "cli" {
		t.Fatalf("providerID = %q", resp.ProviderID)
	}
	if resp.LatencyMs < 0 {
		t.Fatal("latency not recorded")
	}
}

// TestPiDriverParsesLastTextAndSumsUsage covers the two things that actually
// break in production: taking the wrong turn's text, and mis-summing usage.
func TestPiDriverParsesLastTextAndSumsUsage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	bin := fakeBin(t, piStream, "", 0)

	turn, err := PiDriver{}.Run(context.Background(), bin, TurnRequest{
		Prompt:  "do it",
		Workdir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if turn.Text != "final answer" {
		t.Fatalf("text = %q, want the LAST assistant text", turn.Text)
	}
	if turn.SessionID != "01a1b4aa-sess" {
		t.Fatalf("session = %q", turn.SessionID)
	}
	// usage is per-turn, so the correct value is the SUM of all three turns.
	if turn.Usage.InputTokens != 600 {
		t.Fatalf("input tokens = %d, want 600 (100+200+300)", turn.Usage.InputTokens)
	}
	if turn.Usage.OutputTokens != 60 {
		t.Fatalf("output tokens = %d, want 60", turn.Usage.OutputTokens)
	}
	if turn.Usage.CacheReadTokens != 555 {
		t.Fatalf("cacheRead = %d, want 555", turn.Usage.CacheReadTokens)
	}
	if turn.CostUSD < 0.059 || turn.CostUSD > 0.061 {
		t.Fatalf("cost = %v, want ~0.06", turn.CostUSD)
	}
}

// TestPiDriverSkipsNonTextParts guards against losing the answer when the model
// emits thinking + toolCall parts alongside the text.
func TestPiDriverSkipsNonTextParts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	stream := `{"type":"turn_end","message":{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"secret reasoning"},` +
		`{"type":"toolCall","name":"write","arguments":{}},` +
		`{"type":"text","text":"visible answer"}]}}`
	bin := fakeBin(t, stream, "", 0)

	turn, err := PiDriver{}.Run(context.Background(), bin, TurnRequest{Prompt: "x", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if turn.Text != "visible answer" {
		t.Fatalf("text = %q, want only the text part", turn.Text)
	}
	if strings.Contains(turn.Text, "secret reasoning") {
		t.Fatal("thinking content must not leak into the answer")
	}
}

// TestPiDriverArgvAndStdin checks the flags the loop depends on.
func TestPiDriverArgvAndStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	bin, argvFile, stdinFile := argvRecorder(t, `{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}`)

	longPrompt := strings.Repeat("compiler error line\n", 1000) // ~20KB
	_, err := PiDriver{Tools: []string{"read", "write", "bash"}}.Run(context.Background(), bin, TurnRequest{
		Prompt: longPrompt,
		Model:  "provider/model-x",
		System: "be terse",
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	argv, _ := os.ReadFile(argvFile)
	got := string(argv)
	for _, want := range []string{"-p", "--mode\njson", "--no-session", "--model\nprovider/model-x", "read,write,bash"} {
		if !strings.Contains(got, want) {
			t.Fatalf("argv missing %q\nargv:\n%s", want, got)
		}
	}
	if strings.Contains(got, longPrompt) {
		t.Fatal("prompt must go through stdin, not argv (ARG_MAX)")
	}

	stdin, _ := os.ReadFile(stdinFile)
	if strings.TrimSpace(string(stdin)) != strings.TrimSpace(longPrompt) {
		t.Fatalf("stdin prompt mismatch (%d vs %d bytes)", len(stdin), len(longPrompt))
	}
}

// TestPiDriverDropsStartupNoiseFromErrors: pi prints extension warnings to
// stderr; echoing those back to the model would bury the real failure.
func TestPiDriverDropsStartupNoiseFromErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	stderr := "Warning: Extension package \"builtin:mcp\": not loaded\n" +
		"Error: model \"gpt-4o\" is ambiguous across providers"
	bin := fakeBin(t, "", stderr, 1)

	_, err := PiDriver{}.Run(context.Background(), bin, TurnRequest{Prompt: "x", Workdir: t.TempDir()})
	if err == nil {
		t.Fatal("expected failure")
	}
	msg := err.Error()
	if strings.Contains(msg, "Warning:") {
		t.Fatalf("startup warning leaked into the error: %s", msg)
	}
	if !strings.Contains(msg, "ambiguous") {
		t.Fatalf("actionable error missing: %s", msg)
	}
}

// TestPiDriverAbortedRunIsCancellation keeps context cancellation classified
// correctly, otherwise the budget/cancel path would retry a stopped run.
func TestPiDriverAbortedRunIsCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	bin := fakeBin(t, `{"type":"agent_settled","aborted":true}`, "", 0)
	_, err := PiDriver{}.Run(context.Background(), bin, TurnRequest{Prompt: "x", Workdir: t.TempDir()})
	if err == nil || !core.IsAborted(err) {
		t.Fatalf("want abort error, got %v", err)
	}
}

// TestProviderMapsExitCodesToCodes is what makes the router's retry/fallback
// chain work for CLI backends.
func TestProviderMapsExitCodesToCodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	cases := []struct {
		exit int
		code core.Code
	}{
		{1, core.CodeProviderError},
		{2, core.CodeProviderError},
	}
	for _, tc := range cases {
		bin := fakeBin(t, "", "boom", tc.exit)
		p := New("cli", config.ProviderCustom, config.Provider{}, Options{
			Binary: bin, Workdir: t.TempDir(), Driver: PiDriver{},
		})
		_, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
			Messages: []model.Message{{Role: model.RoleUser, Content: "x"}},
		})
		if err == nil {
			t.Fatalf("exit %d: expected error", tc.exit)
		}
		if got := core.CodeOf(err); got != tc.code {
			t.Fatalf("exit %d: code = %s, want %s", tc.exit, got, tc.code)
		}
	}
}

// TestProviderTimeoutIsRetryable: a hung CLI must be retryable, not fatal.
func TestProviderTimeoutIsRetryable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "slow")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := New("cli", config.ProviderCustom, config.Provider{}, Options{
		Binary: bin, Workdir: dir, Driver: PiDriver{}, Timeout: 150 * time.Millisecond,
	})
	_, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: "x"}},
	})
	if err == nil {
		t.Fatal("expected timeout")
	}
	ae, ok := err.(*core.Error)
	if !ok {
		t.Fatalf("want *core.Error, got %T", err)
	}
	if ae.Code != core.CodeProviderTimeout {
		t.Fatalf("code = %s, want PROVIDER_TIMEOUT", ae.Code)
	}
	if !ae.Retryable {
		t.Fatal("timeout must be retryable")
	}
}

// TestFlattenKeepsSinglePromptShort: the codegen loop sends one user message per
// round; wrapping it in a transcript would waste tokens and confuse the CLI.
func TestFlattenKeepsSinglePromptShort(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleSystem, Content: "you are a coder"},
		{Role: model.RoleUser, Content: "fix the build"},
	}
	if got := flatten(msgs); got != "fix the build" {
		t.Fatalf("flatten = %q, want the bare prompt", got)
	}
	if got := systemPrompt(msgs); got != "you are a coder" {
		t.Fatalf("systemPrompt = %q", got)
	}
}

// TestFlattenRendersTranscriptForRetryPaths covers the case where the runner
// replays a tool loop (api backends can hit this; CLI backends should not).
func TestFlattenRendersTranscriptForRetryPaths(t *testing.T) {
	msgs := []model.Message{
		{Role: model.RoleUser, Content: "task"},
		{Role: model.RoleAssistant, Content: "calling read"},
		{Role: model.RoleTool, Name: "read", Content: "file body"},
	}
	got := flatten(msgs)
	for _, want := range []string{"### user", "### assistant", "### tool result (read)", "file body"} {
		if !strings.Contains(got, want) {
			t.Fatalf("transcript missing %q:\n%s", want, got)
		}
	}
}

// TestCodeBuddyDriverParsesStreamJSON covers the Claude-style event shape.
func TestCodeBuddyDriverParsesStreamJSON(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	stream := `{"type":"system","session_id":"cb-sess"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":20,"output_tokens":3}}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`
	bin := fakeBin(t, stream, "", 0)

	turn, err := CodeBuddyDriver{}.Run(context.Background(), bin, TurnRequest{Prompt: "x", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if turn.Text != "done" {
		t.Fatalf("text = %q", turn.Text)
	}
	if turn.Usage.InputTokens != 30 {
		t.Fatalf("input tokens = %d, want 30 (summed)", turn.Usage.InputTokens)
	}
	if turn.SessionID != "cb-sess" {
		t.Fatalf("session = %q", turn.SessionID)
	}
}

// TestCodeBuddyDriverReportsIsError makes a failed CLI run a real error rather
// than an empty successful answer (which would silently "pass" a round).
func TestCodeBuddyDriverReportsIsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	stream := `{"type":"result","subtype":"error","is_error":true,"result":"permission denied on write"}`
	bin := fakeBin(t, stream, "", 0)

	_, err := CodeBuddyDriver{}.Run(context.Background(), bin, TurnRequest{Prompt: "x", Workdir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("want the CLI's own error text, got %v", err)
	}
}

// TestMissingBinaryIsConfigError: a typo in -cli-bin must not look retryable.
func TestMissingBinaryIsConfigError(t *testing.T) {
	p := New("cli", config.ProviderCustom, config.Provider{}, Options{
		Binary: "definitely-not-a-real-cli-binary-xyz",
		Driver: PiDriver{},
		// Workdir must exist or exec fails for a different reason.
		Workdir: t.TempDir(),
	})
	_, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: "x"}},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if got := core.CodeOf(err); got != core.CodeConfigInvalid {
		t.Fatalf("code = %s, want CONFIG_INVALID (missing binary is not retryable)", got)
	}
}

// TestProviderHonoursWorkdir is the safety property that matters most: the CLI
// must run inside the target repo, never inside the agent-loop config dir.
func TestProviderHonoursWorkdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "pwdcli")
	out := filepath.Join(dir, "cwd.txt")
	script := "#!/bin/sh\npwd > " + out + "\n" +
		`echo '{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	workdir := t.TempDir()
	p := New("cli", config.ProviderCustom, config.Provider{}, Options{
		Binary: bin, Workdir: workdir, Driver: PiDriver{},
	})
	if _, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Content: "x"}},
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read cwd: %v", err)
	}
	// macOS /tmp is a symlink; compare resolved paths.
	wantResolved, _ := filepath.EvalSymlinks(workdir)
	gotResolved, _ := filepath.EvalSymlinks(strings.TrimSpace(string(got)))
	if gotResolved != wantResolved {
		t.Fatalf("cli ran in %q, want %q", gotResolved, wantResolved)
	}
}
