package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/guardrail"
	"github.com/corningma/agent-loop/guardrail/builtin"
	"github.com/corningma/agent-loop/mcp"
	"github.com/corningma/agent-loop/memory"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/tool"
	toolbuiltin "github.com/corningma/agent-loop/tool/builtin"
)

// BuildOptions configures the configuration-driven assembly path.
type BuildOptions struct {
	Config *config.Config
	// Root overrides Config.Root for relative paths.
	Root string
	// Tools are registered before the built-in bundle.
	Tools []*tool.Registered
	// Flows are registered into the flow registry.
	Flows []*flow.Definition
	// Builtins selects the built-in tool bundle. Nil disables it entirely.
	Builtins *toolbuiltin.Options
	// Guardrails are appended to the configured ones.
	Guardrails []guardrail.Guardrail
	// Approvals gates destructive tools and human-approval nodes.
	Approvals runner.ApprovalFunc
	// Store overrides the configured persistence.
	Store memory.RunStore
	// LongTerm overrides the configured long-term store.
	LongTerm memory.LongTermStore
	// Providers overrides the provider registry (tests inject mocks).
	Providers *model.ProviderRegistry
	// Logger overrides the configured logger.
	Logger core.Logger
	// Listeners observe every run's event stream.
	Listeners []core.Listener
	// HTTPClient is injected into the built-in providers (tests, proxies).
	HTTPClient model.HTTPClient
	// Tracer overrides the configured JSONL tracer (tests, custom sinks).
	Tracer *Tracer
	// DisableTrace skips JSONL tracing even when configured.
	DisableTrace bool
}

// RegisterBuiltinProviders adds the shipped provider kinds.
func RegisterBuiltinProviders(reg *model.ProviderRegistry, client model.HTTPClient) *model.ProviderRegistry {
	reg.Register("openai", func(id string, cfg config.Provider) model.Provider {
		return providers.NewOpenAI(id, cfg, client)
	})
	reg.Register("anthropic", func(id string, cfg config.Provider) model.Provider {
		return providers.NewAnthropic(id, cfg, client)
	})
	reg.Register("mock", func(id string, cfg config.Provider) model.Provider {
		return providers.NewMock(id, nil, "")
	})
	return reg
}

// Build wires configuration into a runnable Loop.
//
// This is the only place concrete implementations are chosen; every other module
// depends on interfaces, which is what makes swapping providers, stores or
// transports a small change.
func Build(opts BuildOptions) (*Loop, error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, core.NewError(core.CodeConfigInvalid, "config is required")
	}
	root := opts.Root
	if root == "" {
		root = cfg.Root
	}
	if root == "" {
		root = "."
	}

	logger := opts.Logger
	if logger == nil {
		logger = core.NewLogger(core.LoggerOptions{
			Level: core.ParseLogLevel(cfg.Observability.LogLevel),
			JSON:  cfg.Observability.JSONOutput(),
		})
	}

	providersReg := opts.Providers
	if providersReg == nil {
		providersReg = model.NewProviderRegistry()
		RegisterBuiltinProviders(providersReg, opts.HTTPClient)
		if err := providersReg.Init(cfg); err != nil {
			return nil, err
		}
	}
	modelsReg := model.NewModelRegistry(cfg.Models)
	router := model.NewRouter(modelsReg, providersReg)

	tools := tool.NewRegistry()
	for _, t := range opts.Tools {
		if err := tools.TryRegister(t); err != nil {
			return nil, err
		}
	}

	// MCP servers: their tools join the same registry as built-ins, so agent.Tools
	// narrowing and policy allow/deny apply to them unchanged. A server that fails
	// to start aborts the build: silently continuing would make an agent look like
	// it "found nothing" instead of "could not ask".
	mcpCloser := func() {}
	if len(cfg.MCP.Servers) > 0 {
		servers := make([]mcp.ServerConfig, 0, len(cfg.MCP.Servers))
		for _, s := range cfg.MCP.Servers {
			if s.Name == "" {
				return nil, core.NewError(core.CodeConfigInvalid, "mcp server needs a name")
			}
			servers = append(servers, mcp.ServerConfig{
				Name:    s.Name,
				Command: s.Command,
				Args:    s.Args,
				Env:     expandEnvList(s.Env),
				Dir:     resolvePath(root, s.Dir),
				Tools:   s.Tools,
				Timeout: s.Timeout.Duration,
			})
		}
		mcpTools, closer, err := mcp.Tools(context.Background(), servers)
		if err != nil {
			return nil, err
		}
		mcpCloser = closer
		for _, t := range mcpTools {
			if regErr := tools.TryRegister(t); regErr != nil {
				mcpCloser()
				return nil, regErr
			}
		}
	}

	if opts.Builtins != nil {
		builtinOpts := *opts.Builtins
		if builtinOpts.WorkspaceRoot == "" {
			builtinOpts.WorkspaceRoot = root
		}
		toolbuiltin.Register(tools, builtinOpts)
	}

	guardrails, err := builtin.Build(cfg.Guardrails)
	if err != nil {
		return nil, err
	}
	guardrails = append(guardrails, opts.Guardrails...)

	store := opts.Store
	if store == nil && cfg.Memory.Persists() {
		dir := cfg.Memory.Dir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		fileStore, fsErr := memory.NewFileStore(dir)
		if fsErr != nil {
			return nil, fsErr
		}
		store = fileStore
	}

	longTerm := opts.LongTerm
	if longTerm == nil && cfg.Memory.LongTerm.Enabled {
		dir := cfg.Memory.LongTerm.Dir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		lt, ltErr := memory.NewFileLongTerm(dir, cfg.Memory.LongTerm.MaxEntries)
		if ltErr != nil {
			return nil, ltErr
		}
		longTerm = lt
	}

	// Skills are resolved once per Loop; a bad reference fails the build rather
	// than silently running an agent without its methodology.
	skillsIdx, skErr := buildSkillIndex(cfg)
	if skErr != nil {
		mcpCloser()
		return nil, skErr
	}

	flows := flow.NewRegistry()
	// Declarative pipelines from YAML are compiled here, so a business adds a
	// flow by editing config instead of writing Go. Compiled definitions are
	// appended after the programmatic ones: an explicit Go flow wins on a name
	// clash, because that is the more specific intent.
	declarative, compileErr := CompilePipelines(cfg.Pipelines)
	if compileErr != nil {
		return nil, compileErr
	}
	allFlows := append(append([]*flow.Definition{}, opts.Flows...), declarative...)
	for _, def := range allFlows {
		if regErr := flows.Register(def); regErr != nil {
			return nil, regErr
		}
	}

	tracer := opts.Tracer
	if tracer == nil && cfg.Observability.TracingEnabled() && !opts.DisableTrace {
		dir := cfg.Observability.TraceDir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		tr, trErr := NewTracer(dir, cfg.Observability.RedactKeys, false)
		if trErr != nil {
			return nil, trErr
		}
		tracer = tr
	}

	return New(Options{
		Config:     cfg,
		Logger:     logger,
		Tools:      tools,
		Flows:      flows,
		Guardrails: guardrails,
		Store:      store,
		LongTerm:   longTerm,
		Approvals:  opts.Approvals,
		Tracer:     tracer,
		Router:     router,
		ModelsReg:  modelsReg,
		Providers:  providersReg,
		Listeners:  opts.Listeners,
		skills:     skillsIdx,
		// Closing this tears down the MCP child processes when the loop closes.
		closers: []func(){mcpCloser},
	}), nil
}

// ValidateConfig is a convenience for CLI subcommands.
func ValidateConfig(cfg *config.Config) error { return config.Validate(cfg) }

// expandEnvList resolves "$VAR" and "${VAR}" inside an env list.
//
// MCP server env values routinely carry credentials, so they are written as
// ${AMAP_KEY} in config rather than pasted in. An unresolved variable stays
// empty rather than aborting: the server itself will report the missing
// credential, and its message names the service.
func expandEnvList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		out = append(out, os.Expand(raw, os.Getenv))
	}
	return out
}

// resolvePath makes a configured path absolute relative to the config root.
func resolvePath(root, p string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}

// ensure strings stays referenced if expandEnvList is simplified later.
var _ = strings.TrimSpace
