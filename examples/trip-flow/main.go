// Command trip-flow is a complete business example: a declarative pipeline that
// mounts a skill for requirement analysis and two MCP servers for route and
// hotel lookup.
//
//	export AMAP_API_KEY=...      # 高德
//	export MEITUAN_TOKEN=...     # 美团
//	export OPENAI_API_KEY=...    # 模型
//
//	go run ./examples/trip-flow \
//	  -input '{"origin":"深圳","destination":"北京"}' \
//	  -choices "train,hotel-a"
//
//	go run ./examples/trip-flow -dry-run -mock \
//	  -input '{"origin":"深圳","destination":"北京","wantRebook":true}' \
//	  -choices "train,plane,hotel-b"
//
// The Go in this file is deliberately small: it registers actions, loads config,
// and supplies an interactive chooser. Everything about WHEN those run — and how
// the human decides in between — lives in config/trip-planner.yaml.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
	"github.com/enterprise/agentloop/runtime"
	"github.com/enterprise/agentloop/server"
	toolbuiltin "github.com/enterprise/agentloop/tool/builtin"

	"trip-flow/actions"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("trip-flow", flag.ContinueOnError)
	// Relative to the module directory: this is meant to be run as
	//   cd examples/trip-flow && go run .
	// so a repo-root-relative default would resolve to a path that does not exist.
	configPath := fs.String("config", "config/trip-planner.yaml", "config file")
	flowName := fs.String("flow", "trip-planner", "pipeline name")
	inputJSON := fs.String("input", `{"origin":"深圳","destination":"北京"}`, "flow input as JSON")
	dryRun := fs.Bool("dry-run", true, "return canned data instead of calling real services")
	// -mock swaps the config for one that uses the mock provider, so the whole
	// graph (including the rebook edge) is exercisable without an API key.
	mock := fs.Bool("mock", false, "use the mock provider instead of the configured model")
	choices := fs.String("choices", "", "comma-separated answers for choose nodes, in order")
	// -serve runs the HTTP server + viewer instead of a single run, so the
	// browser can inspect this flow's structure and execute it interactively.
	serve := fs.Bool("serve", false, "serve the HTTP API and viewer instead of running once")
	port := fs.Int("port", 8787, "port for -serve")
	// -host defaults to loopback. Set 0.0.0.0 to reach the viewer from another
	// machine; that is an explicit choice because it exposes the API on the LAN.
	host := fs.String("host", "", "listen host for -serve (0.0.0.0 exposes it on the LAN)")
	uiDir := fs.String("ui", "", "static directory to serve at / (defaults to ../viewer when -serve)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	actions.Register(*dryRun)

	if *mock {
		// A mock run spawns no MCP servers, so it must not demand real API keys.
		// Default to the bundled mock config, but ONLY when the caller did not pass
		// -config: silently overriding an explicit path made "I edited my YAML and
		// nothing changed" the default experience.
		explicitConfig := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "config" {
				explicitConfig = true
			}
		})
		if !explicitConfig {
			*configPath = filepath.Join(filepath.Dir(*configPath), "trip-planner.mock.yaml")
		}
	}
	cfg, err := config.Load(config.LoadOptions{
		Path:               *configPath,
		ApplyEnvOverrides:  true,
		ResolvePromptFiles: true,
	})
	if err != nil {
		return err
	}
	if *mock {
		if err := applyMock(cfg); err != nil {
			return err
		}
	}

	loop, err := runtime.Build(runtime.BuildOptions{
		Config: cfg,
		Builtins: &toolbuiltin.Options{
			WorkspaceRoot: cfg.Root,
			Control:       true,
		},
	})
	if err != nil {
		// An MCP server that fails to start surfaces here, by design: an agent
		// that cannot ask the route server looks like "no routes found".
		return err
	}
	defer loop.Close()

	if *serve {
		return serveViewer(loop, cfg, *host, *port, *uiDir)
	}

	input := map[string]any{}
	if err := json.Unmarshal([]byte(*inputJSON), &input); err != nil {
		return fmt.Errorf("invalid -input JSON: %w", err)
	}

	queue := splitCSV(*choices)

	res, err := loop.RunFlow(context.Background(), *flowName, input, runtime.FlowOptions{
		Chooser: scriptedChooser(&queue),
	})
	if err != nil {
		return err
	}

	for _, tr := range res.Trace {
		fmt.Printf("  %-18s %-8s visits=%d\n", tr.NodeID, tr.Status, tr.Visits)
	}
	if res.Error != nil {
		fmt.Printf("\n[flow error] %s: %s\n", res.Error.Code, res.Error.Message)
	}
	out, _ := json.MarshalIndent(res.Result, "", "  ")
	fmt.Printf("\n=== result ===\n%s\n", out)
	if res.Status != "completed" {
		return fmt.Errorf("flow finished with status %s", res.Status)
	}
	return nil
}

// scriptedChooser answers choose nodes in order, falling back to the first
// option when the queue is empty.
func scriptedChooser(queue *[]string) func(context.Context, string, []flow.Choice) (string, error) {
	return func(_ context.Context, question string, options []flow.Choice) (string, error) {
		fmt.Printf("\n[choose] %s\n", question)
		for i, o := range options {
			fmt.Printf("  %d) %s  (%s)\n", i+1, o.Label, o.Value)
		}
		if len(*queue) == 0 {
			fmt.Printf("  -> (no answer queued) picking %q\n", options[0].Value)
			return options[0].Value, nil
		}
		pick := (*queue)[0]
		*queue = (*queue)[1:]
		fmt.Printf("  -> %q\n", pick)
		return pick, nil
	}
}

// applyMock rewrites the config to use the built-in mock provider.
//
// Only providers/models/agents are touched: the MCP declarations are dropped
// because a mock run must not spawn real servers, and the pipeline's agent nodes
// are re-pointed at agents that use the mock model.
func applyMock(cfg *config.Config) error {
	cfg.Providers = map[string]config.Provider{
		"mock": {Kind: config.ProviderMock},
	}
	cfg.Models = []config.Model{{
		ID: "mock", Model: "mock-1", Provider: "mock",
		ContextWindow: 32000, MaxOutputTokens: 1024,
	}}
	cfg.MCP.Servers = nil
	// Keep the agents (and therefore their skills and tool allowlists) but move
	// them onto the mock model, so the pipeline shape stays identical.
	for i := range cfg.Agents {
		cfg.Agents[i].Model = "mock"
		// Mock has no real MCP tools available; finish is enough to drive the graph.
		cfg.Agents[i].Tools = []string{"finish"}
		cfg.Agents[i].Policy = config.Policy{Allow: []string{"finish"}}
	}
	// Node-level model overrides must also resolve against the mock model set.
	for i := range cfg.Pipelines {
		for j := range cfg.Pipelines[i].Nodes {
			if cfg.Pipelines[i].Nodes[j].Model != "" {
				cfg.Pipelines[i].Nodes[j].Model = "mock"
			}
		}
	}
	return config.Validate(cfg)
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

var _ = core.CodeInternal

// serveViewer runs the HTTP API plus the bundled viewer.
//
// The viewer lives in the engine repo's examples/viewer; -ui overrides it so a
// deployed instance can ship its own page.
func serveViewer(loop *runtime.Loop, cfg *config.Config, host string, port int, uiDir string) error {
	if uiDir == "" {
		// Default: the sibling viewer directory. Resolved relative to this
		// module so `cd examples/trip-flow && go run . -serve` works, and
		// skipped silently when absent rather than failing the server.
		candidate := filepath.Join("..", "viewer")
		if _, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil {
			uiDir = candidate
		}
	}

	serverCfg := cfg.Server
	if port > 0 {
		serverCfg.Port = port
	}
	if host != "" {
		serverCfg.Host = host
	}
	srv := server.New(loop, serverCfg, loop.Logger())
	if uiDir != "" {
		srv.ServeUI(uiDir)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpServer := &http.Server{
		Addr:              serverCfg.Addr(),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	// Print the address that actually works from here, plus a reminder when the
	// bind is loopback-only: "I cannot reach it" is almost always this.
	bind := serverCfg.Host
	if bind == "" {
		bind = "127.0.0.1"
	}
	fmt.Printf("viewer: http://%s:%d/\n", bind, serverCfg.Port)
	if bind == "127.0.0.1" || bind == "localhost" {
		fmt.Printf("       (loopback only; add -host 0.0.0.0 to reach it from another machine)\n")
	}
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
