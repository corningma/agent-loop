// Package internaltest provides the shared test harness: a fully wired Loop
// backed by a deterministic mock provider.
package internaltest

import (
	"testing"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/runtime"
	"github.com/corningma/agent-loop/tool"
	toolbuiltin "github.com/corningma/agent-loop/tool/builtin"
)

// Harness is a ready-to-use loop plus its mock provider.
type Harness struct {
	Loop     *runtime.Loop
	Provider *providers.Mock
	Cfg      *config.Config
}

// Options customises the harness.
type Options struct {
	Script    []providers.MockScript
	Tools     []*tool.Registered
	Agents    []config.Agent
	Budget    config.Budget
	Guardrail []config.GuardrailDef
	Policy    config.Policy
	ToolNames []string
	Approvals runner.ApprovalFunc
}

// New builds a harness. The caller must Close the returned Harness.
func New(t *testing.T, opts Options) *Harness {
	t.Helper()

	agents := opts.Agents
	if len(agents) == 0 {
		agents = []config.Agent{{
			ID:           "tester",
			Model:        "test-model",
			SystemPrompt: "You are a test agent.",
			Tools:        opts.ToolNames,
			Policy:       opts.Policy,
			Budget:       opts.Budget,
		}}
	}

	budget := opts.Budget
	if budget.MaxTurns == 0 {
		budget = config.ResolveBudget(budget)
	}

	cfg := &config.Config{
		Version: config.Version,
		Defaults: config.Defaults{
			Model:  "test-model",
			Budget: budget,
			Retry:  config.RetryConfig{Attempts: 2, Base: config.Duration{Duration: time.Millisecond}, Max: config.Duration{Duration: 2 * time.Millisecond}, Jitter: floatPtr(0)},
			Policy: config.ResolvePolicy(opts.Policy),
		},
		Providers: map[string]config.Provider{"mock": {Kind: config.ProviderMock}},
		Models: []config.Model{{
			ID:              "test-model",
			Model:           "mock-large",
			Provider:        "mock",
			ContextWindow:   32_000,
			MaxOutputTokens: 1024,
			Pricing:         &config.Pricing{InputPerMTok: 3, OutputPerMTok: 15},
		}},
		Agents:     agents,
		Guardrails: opts.Guardrail,
		Memory:     config.DefaultMemory(),
		Observability: config.Observability{
			LogLevel: "silent",
			TraceDir: t.TempDir(),
		},
		Server: config.Server{Host: "127.0.0.1", Port: 0, MaxBodyBytes: 1 << 20},
		Custom: map[string]any{},
	}
	cfg.Memory.Persist = boolPtr(false)
	cfg.Root = t.TempDir()

	mock := providers.NewMock("mock", opts.Script, "done")
	registry := model.NewProviderRegistry()
	registry.Set("mock", mock)

	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Tools:     opts.Tools,
		Builtins:  &toolbuiltin.Options{Control: true, Scratchpad: true},
		Providers: registry,
		Logger:    core.SilentLogger(),
		Approvals: opts.Approvals,
	})
	if err != nil {
		t.Fatalf("build loop: %v", err)
	}
	t.Cleanup(func() { _ = loop.Close() })

	return &Harness{Loop: loop, Provider: mock, Cfg: cfg}
}

func boolPtr(b bool) *bool        { return &b }
func floatPtr(f float64) *float64 { return &f }
