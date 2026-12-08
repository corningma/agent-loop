// Package cliagent adapts external coding-agent CLIs (pi, codebuddy, claude
// code, …) into agent-loop model.Provider implementations.
//
// Why a Provider and not a Tool:
//
//	The whole point of the codegen loop is that ONE agent turn = "write the code".
//	Modelling the CLI as a Provider keeps the runner's tool loop, budget, retries,
//	retry/fallback chain and cost accounting intact, while the CLI is free to run
//	its own internal tool loop (read/edit/bash) inside that single turn.
//
// The adapter is deliberately dumb about the CLI's own JSON: each CLI ships a
// small "driver" that knows how to build argv, feed stdin and read the final
// assistant text + usage out of its event stream.
package cliagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// Turn is what a driver returns for one CLI invocation.
type Turn struct {
	Text      string
	Usage     model.Usage
	SessionID string
	CostUSD   float64
	// Raw is kept for tracing (never sent back to the model).
	Raw []byte
}

// TurnRequest is everything a driver may need to build one invocation.
type TurnRequest struct {
	Prompt   string
	Workdir  string
	System   string
	Model    string
	Session  string
	MaxTurns int
}

// Driver knows one CLI's flags and output format.
type Driver interface {
	Name() string
	// Run performs one non-interactive invocation.
	Run(ctx context.Context, bin string, req TurnRequest) (*Turn, error)
}

// Options configures the generic exec-backed provider.
type Options struct {
	// Binary is the executable to run (resolved via PATH).
	Binary string
	// Workdir is where the CLI runs. Every file it writes lands here, so this
	// must be the target repository, not the agent-loop config directory.
	Workdir string
	// Timeout bounds one invocation.
	Timeout time.Duration
	// Env is appended to the process environment (KEY=VALUE).
	Env []string
	// MaxTurns is forwarded to the CLI's own loop budget when supported.
	MaxTurns int
	// Driver defaults to PiDriver.
	Driver Driver
}

// Provider is a model.Provider backed by an external CLI process.
type Provider struct {
	id      string
	kind    config.ProviderKind
	cfg     config.Provider
	opts    Options
	session string
}

// New builds a provider.
func New(id string, kind config.ProviderKind, cfg config.Provider, opts Options) *Provider {
	if opts.Driver == nil {
		opts.Driver = PiDriver{}
	}
	if opts.Binary == "" {
		opts.Binary = opts.Driver.Name()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = cfg.Timeout.Duration
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Minute
	}
	if opts.Workdir == "" {
		opts.Workdir, _ = os.Getwd()
	}
	return &Provider{id: id, kind: kind, cfg: cfg, opts: opts}
}

// ID implements model.Provider.
func (p *Provider) ID() string { return p.id }

// Kind implements model.Provider.
func (p *Provider) Kind() config.ProviderKind { return p.kind }

// WithSession pins a CLI session id so successive turns keep their context.
// Empty means "start fresh each call", which is what the codegen loop wants:
// every round gets a clean context plus the exact compiler errors.
func (p *Provider) WithSession(id string) *Provider {
	p.session = id
	return p
}

// Complete runs the CLI once and normalises its output.
func (p *Provider) Complete(pc model.ProviderContext, req model.Request) (*model.Response, error) {
	started := time.Now()

	prompt := flatten(req.Messages)
	if strings.TrimSpace(prompt) == "" {
		return nil, core.NewError(core.CodeProviderError, "%s: empty prompt", p.id)
	}

	ctx := pc.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, p.opts.Timeout)
	defer cancel()

	turnReq := TurnRequest{
		Prompt:   prompt,
		Workdir:  p.opts.Workdir,
		System:   systemPrompt(req.Messages),
		Model:    p.opts.ModelRef(req),
		Session:  p.session,
		MaxTurns: p.opts.MaxTurns,
	}

	turn, err := p.opts.Driver.Run(ctx, p.opts.Binary, turnReq)
	if err != nil {
		return nil, classify(p.id, err, ctx, p.opts.Timeout)
	}

	return &model.Response{
		ID:           fmt.Sprintf("%s_%d", p.id, started.UnixNano()),
		Model:        req.Model.Model,
		Content:      turn.Text,
		FinishReason: model.FinishStop,
		Usage:        turn.Usage,
		LatencyMs:    time.Since(started).Milliseconds(),
		ProviderID:   p.id,
		Raw:          turn.Raw,
	}, nil
}

// ModelRef resolves the CLI's own model selector. Priority:
// provider.ExtraBody["cliModel"] > provider.Module > "" (CLI default).
func (o Options) ModelRef(req model.Request) string {
	if req.Model.Model != "" {
		return req.Model.Model
	}
	return ""
}

// ---------------------------------------------------------------------------
// error classification
// ---------------------------------------------------------------------------

func classify(id string, err error, ctx context.Context, timeout time.Duration) error {
	// Process-level cases first: they are the ones a retry policy cares about.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		switch code {
		case 429:
			return core.NewError(core.CodeProviderRateLimit,
				"%s: rate limited (exit %d)", id, code).WithRetryable(true)
		case 124:
			return core.NewError(core.CodeProviderTimeout,
				"%s: timed out after %s", id, timeout).WithRetryable(true)
		}
		return core.Wrap(core.CodeProviderError, err,
			"%s: CLI exited with code %d: %s", id, code, strings.TrimSpace(lastLines(err.Error(), 5)))
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return core.NewError(core.CodeProviderTimeout,
			"%s: timed out after %s", id, timeout).WithRetryable(true)
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return core.AbortError(id)
	case errors.Is(err, exec.ErrNotFound):
		return core.NewError(core.CodeConfigInvalid,
			"%s: CLI binary not found in PATH", id)
	}
	return core.Wrap(core.CodeProviderError, err, "%s: invoke CLI", id)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// message flattening
// ---------------------------------------------------------------------------

// flatten renders the runner's chat history into the single prompt string a
// CLI expects. The last user message is the current instruction; earlier turns
// are included as a transcript so a --continue-less invocation still has
// context (the codegen loop keeps those short on purpose).
func flatten(msgs []model.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	// Fast path: exactly one user message is the common case.
	nonSystem := make([]model.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == model.RoleSystem {
			continue
		}
		nonSystem = append(nonSystem, m)
	}
	if len(nonSystem) == 1 && nonSystem[0].Role == model.RoleUser {
		return nonSystem[0].Content
	}

	var b strings.Builder
	for _, m := range nonSystem {
		switch m.Role {
		case model.RoleUser:
			b.WriteString("### user\n")
			b.WriteString(m.Content)
			b.WriteString("\n\n")
		case model.RoleAssistant:
			b.WriteString("### assistant\n")
			b.WriteString(m.Content)
			b.WriteString("\n\n")
		case model.RoleTool:
			b.WriteString("### tool result (")
			b.WriteString(m.Name)
			b.WriteString(")\n")
			b.WriteString(m.Content)
			b.WriteString("\n\n")
		}
	}
	b.WriteString("### user\nContinue the task using the context above.")
	return b.String()
}

func systemPrompt(msgs []model.Message) string {
	var parts []string
	for _, m := range msgs {
		if m.Role == model.RoleSystem && strings.TrimSpace(m.Content) != "" {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ---------------------------------------------------------------------------
// shared helpers for drivers
// ---------------------------------------------------------------------------
