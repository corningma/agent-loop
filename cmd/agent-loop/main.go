// Command agent-loop is the CLI: run agents, execute flows, serve the API and
// gate CI on eval suites.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/eval"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/runtime"
	"github.com/corningma/agent-loop/server"
	"github.com/corningma/agent-loop/tool"
	toolbuiltin "github.com/corningma/agent-loop/tool/builtin"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		var ae *core.Error
		if ok := asAgentError(err, &ae); ok {
			fmt.Fprintf(os.Stderr, "error [%s]: %s\n", ae.Code, ae.Message)
			if ae.Details != nil && verbose {
				pretty, _ := json.MarshalIndent(ae.Details, "", "  ")
				fmt.Fprintf(os.Stderr, "%s\n", pretty)
			}
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

var verbose bool

func asAgentError(err error, target **core.Error) bool {
	if ae, ok := err.(*core.Error); ok {
		*target = ae
		return true
	}
	return false
}

func run(args []string) error {
	if len(args) == 0 {
		printHelp()
		return nil
	}
	command := args[0]
	rest := args[1:]

	switch command {
	case "help", "-h", "--help":
		printHelp()
		return nil
	case "version":
		fmt.Println("agent-loop", config.Version)
		return nil
	case "validate":
		return cmdValidate(rest)
	case "list":
		return cmdList(rest)
	case "run":
		return cmdRun(rest)
	case "flow":
		return cmdFlow(rest)
	case "serve":
		return cmdServe(rest)
	case "eval":
		return cmdEval(rest)
	default:
		printHelp()
		return core.NewError(core.CodeValidationFailed, "unknown command %q", command)
	}
}

func printHelp() {
	fmt.Print(`agent-loop — configurable LLM agent runtime

USAGE
  agent-loop <command> [options]

COMMANDS
  run        Run a single agent to completion
               --agent <id> --message "<text>" [--input '<json>'] [--max-turns N]
               [--config <path>] [--json] [--verbose]
  flow       Execute a flow definition
               --flow <name> [--input '<json>'] [--config <path>]
  serve      Start the HTTP API
               [--host 0.0.0.0] [--port 8787] [--config <path>]
  validate   Parse and validate the config, print a summary
               [--config <path>]
  list       List configured agents and flows
               [--config <path>]
  eval       Run an eval suite (Go file registered by name)
               --suite <name> [--min-score 1.0] [--concurrency N]
  version    Print the schema version
  help       Show this help

ENVIRONMENT
  AGENT_LOOP_MODEL, AGENT_LOOP_LOG_LEVEL, AGENT_LOOP_SERVER_PORT,
  AGENT_LOOP_SERVER_HOST, AGENT_LOOP_API_KEY, AGENT_LOOP_MAX_TURNS,
  AGENT_LOOP_MAX_COST_USD, AGENT_LOOP_PROVIDER_API_KEY
`)
}

// --- shared plumbing -------------------------------------------------------

type buildOptions struct {
	configPath string
	flows      []*flow.Definition
	tools      []*tool.Registered
	disableFS  bool
}

func loadLoop(opts buildOptions) (*runtime.Loop, error) {
	cfg, err := config.Load(config.LoadOptions{
		Path:               opts.configPath,
		ApplyEnvOverrides:  true,
		ResolvePromptFiles: true,
	})
	if err != nil {
		return nil, err
	}
	builtinOpts := &toolbuiltin.Options{
		WorkspaceRoot: cfg.Root,
		Control:       true,
		Scratchpad:    true,
		HTTP: &toolbuiltin.HTTPOptions{
			AllowHosts: stringSliceFromCustom(cfg.Custom, "httpAllowHosts"),
			Timeout:    20 * time.Second,
		},
	}
	if opts.disableFS {
		builtinOpts.FS.Root = ""
		builtinOpts.WorkspaceRoot = ""
	}

	// Example flows ship as Go code; a real deployment registers its own.
	flows := append(DefaultFlows(), opts.flows...)

	return runtime.Build(runtime.BuildOptions{
		Config:   cfg,
		Tools:    opts.tools,
		Flows:    flows,
		Builtins: builtinOpts,
	})
}

func stringSliceFromCustom(custom map[string]any, key string) []string {
	raw, ok := custom[key]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// --- commands --------------------------------------------------------------

func cmdValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file or directory")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(config.LoadOptions{
		Path:               *configPath,
		ApplyEnvOverrides:  true,
		ResolvePromptFiles: true,
	})
	if err != nil {
		return err
	}
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:   cfg,
		Flows:    DefaultFlows(),
		Builtins: &toolbuiltin.Options{WorkspaceRoot: cfg.Root, Control: true, Scratchpad: true},
		Providers: func() *model.ProviderRegistry {
			// Validation must not require real credentials.
			reg := model.NewProviderRegistry()
			runtime.RegisterBuiltinProviders(reg, nil)
			_ = reg.Init(cfg)
			return reg
		}(),
		DisableTrace: true,
	})
	if err != nil {
		return err
	}

	modelIDs := make([]string, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		modelIDs = append(modelIDs, m.ID)
	}
	agentIDs := make([]string, 0, len(cfg.Agents))
	for _, a := range cfg.Agents {
		agentIDs = append(agentIDs, a.ID)
	}
	var guardrailSummary []string
	for _, g := range cfg.Guardrails {
		guardrailSummary = append(guardrailSummary, fmt.Sprintf("%s(%s/%s)", g.ID, g.Stage, g.Action))
	}

	fmt.Println("config OK")
	fmt.Printf("  agents:      %s\n", strings.Join(agentIDs, ", "))
	fmt.Printf("  models:      %s\n", strings.Join(modelIDs, ", "))
	fmt.Printf("  providers:   %s\n", strings.Join(loop.Providers.List(), ", "))
	fmt.Printf("  tools:       %d registered (%s)\n", len(loop.Tools.Names()), strings.Join(loop.Tools.Names(), ", "))
	if len(guardrailSummary) == 0 {
		fmt.Println("  guardrails:  none")
	} else {
		fmt.Printf("  guardrails:  %s\n", strings.Join(guardrailSummary, ", "))
	}
	fmt.Printf("  flows:       %s\n", strings.Join(loop.Flows.Names(), ", "))
	return nil
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file or directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(config.LoadOptions{Path: *configPath, ResolvePromptFiles: false})
	if err != nil {
		return err
	}

	fmt.Println("agents:")
	for _, a := range cfg.Agents {
		tools := "all"
		if len(a.Tools) > 0 {
			tools = strings.Join(a.Tools, ",")
		}
		fmt.Printf("  %-24s model=%-12s tools=%-28s %s\n", a.ID, a.Model, tools, a.Description)
	}
	fmt.Println()
	fmt.Println("flows:")
	for _, f := range DefaultFlows() {
		fmt.Printf("  %-24s entry=%-16s nodes=%d  %s\n", f.Name, f.Entry, len(f.Nodes), f.Description)
	}
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file or directory")
	agent := fs.String("agent", "", "agent id")
	message := fs.String("message", "", "user message")
	inputJSON := fs.String("input", "", "structured inputs as JSON")
	maxTurns := fs.Int("max-turns", 0, "override the turn budget")
	jsonOut := fs.Bool("json", false, "print the full result as JSON")
	fs.BoolVar(&verbose, "verbose", false, "print events as they happen")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *agent == "" || *message == "" {
		return core.NewError(core.CodeValidationFailed, `usage: agent-loop run --agent <id> --message "<text>"`)
	}

	loop, err := loadLoop(buildOptions{configPath: *configPath})
	if err != nil {
		return err
	}
	defer loop.Close()

	var inputs map[string]any
	if *inputJSON != "" {
		if err := json.Unmarshal([]byte(*inputJSON), &inputs); err != nil {
			return core.NewError(core.CodeValidationFailed, "invalid --input JSON: %v", err)
		}
	}

	var onEvent core.Listener
	if verbose {
		onEvent = func(ev core.Event) {
			data, _ := json.Marshal(ev.Data)
			fmt.Fprintf(os.Stderr, "[%s] %s\n", ev.Type, data)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	result, err := loop.Run(ctx, *agent, runner.Input{
		Message: *message, Inputs: inputs, MaxTurns: *maxTurns,
	}, runtime.RunOptions{OnEvent: onEvent})
	if err != nil {
		return err
	}

	if *jsonOut {
		return printJSON(result)
	}
	fmt.Printf("status : %s\n", result.Status)
	fmt.Printf("output : %s\n", result.Output)
	if len(result.ToolCalls) > 0 {
		names := make([]string, 0, len(result.ToolCalls))
		for _, tc := range result.ToolCalls {
			names = append(names, tc.Name)
		}
		fmt.Printf("tools  : %s\n", strings.Join(names, ", "))
	}
	fmt.Printf("turns  : %d   cost: $%.6f   %dms\n", result.Turns, result.CostUSD, result.DurationMs)
	if result.Error != nil {
		fmt.Printf("error  : %s %s\n", result.Error.Code, result.Error.Message)
		return core.NewError(core.CodeInternal, "run finished with status %s", result.Status)
	}
	return nil
}

func cmdFlow(args []string) error {
	fs := flag.NewFlagSet("flow", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file or directory")
	flowName := fs.String("flow", "", "flow name")
	inputJSON := fs.String("input", "", "flow input as JSON")
	fs.BoolVar(&verbose, "verbose", false, "print events")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *flowName == "" {
		return core.NewError(core.CodeValidationFailed, "usage: agent-loop flow --flow <name> [--input '<json>']")
	}

	loop, err := loadLoop(buildOptions{configPath: *configPath})
	if err != nil {
		return err
	}
	defer loop.Close()

	input := map[string]any{}
	if *inputJSON != "" {
		if err := json.Unmarshal([]byte(*inputJSON), &input); err != nil {
			return core.NewError(core.CodeValidationFailed, "invalid --input JSON: %v", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var onEvent core.Listener
	if verbose {
		onEvent = func(ev core.Event) {
			data, _ := json.Marshal(ev.Data)
			fmt.Fprintf(os.Stderr, "[%s] %s\n", ev.Type, data)
		}
	}

	result, err := loop.RunFlow(ctx, *flowName, input, runtime.FlowOptions{
		OnEvent: onEvent,
		Approver: func(_ context.Context, question string) (bool, error) {
			fmt.Fprintf(os.Stderr, "[approval] %s -> approved (non-interactive CLI)\n", question)
			return true, nil
		},
	})
	if err != nil {
		return err
	}
	if err := printJSON(result); err != nil {
		return err
	}
	if result.Status != "completed" {
		return core.NewError(core.CodeInternal, "flow finished with status %s", result.Status)
	}
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", "", "config file or directory")
	port := fs.Int("port", 0, "listen port")
	host := fs.String("host", "", "listen host")
	// -ui serves a static directory at "/" so the bundled viewer (or any page)
	// can call the API same-origin. Off by default: serving a directory is an
	// explicit decision, not a side effect of starting the server.
	uiDir := fs.String("ui", "", "serve static files from this directory at /")
	if err := fs.Parse(args); err != nil {
		return err
	}

	loop, err := loadLoop(buildOptions{configPath: *configPath})
	if err != nil {
		return err
	}
	defer loop.Close()

	cfg := loop.Config.Server
	if *port > 0 {
		cfg.Port = *port
	}
	if *host != "" {
		cfg.Host = *host
	}

	srv := server.New(loop, cfg, loop.Logger())
	if *uiDir != "" {
		srv.ServeUI(*uiDir)
	}
	httpServer := &serverRunner{srv: srv, addr: cfg.Addr()}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return httpServer.start(ctx, loop)
}

func cmdEval(args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	suite := fs.String("suite", "smoke", "registered suite name")
	configPath := fs.String("config", "", "config file or directory")
	minScore := fs.Float64("min-score", 1.0, "exit non-zero below this score")
	concurrency := fs.Int("concurrency", 1, "parallel cases")
	if err := fs.Parse(args); err != nil {
		return err
	}

	def, ok := Suites[*suite]
	if !ok {
		names := make([]string, 0, len(Suites))
		for k := range Suites {
			names = append(names, k)
		}
		sort.Strings(names)
		return core.NewError(core.CodeValidationFailed,
			"unknown suite %q (registered: %v)", *suite, names)
	}

	cfg, err := config.Load(config.LoadOptions{
		Path:               *configPath,
		ApplyEnvOverrides:  true,
		ResolvePromptFiles: true,
		Overrides:          def.Overrides,
	})
	if err != nil {
		return err
	}
	if def.Overrides != nil {
		// Recomputed after overrides so validation sees the patched graph.
		if err := config.Validate(cfg); err != nil {
			return err
		}
	}

	loop, err := runtime.Build(runtime.BuildOptions{
		Config:   cfg,
		Flows:    DefaultFlows(),
		Tools:    def.Tools,
		Builtins: &toolbuiltin.Options{WorkspaceRoot: cfg.Root, Control: true, Scratchpad: true},
		Providers: func() *model.ProviderRegistry {
			if def.Providers != nil {
				return def.Providers
			}
			reg := model.NewProviderRegistry()
			runtime.RegisterBuiltinProviders(reg, nil)
			if err := reg.Init(cfg); err != nil {
				panic(err)
			}
			return reg
		}(),
		DisableTrace: true,
	})
	if err != nil {
		return err
	}
	defer loop.Close()

	report, err := eval.Run(context.Background(), loop, *suite, def.Cases, eval.Options{Concurrency: *concurrency})
	if err != nil {
		return err
	}
	if err := printJSON(report); err != nil {
		return err
	}
	if report.Score < *minScore {
		return core.NewError(core.CodeInternal, "score %.2f is below the required %.2f", report.Score, *minScore)
	}
	return nil
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func absPath(p string) string {
	if p == "" {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}
