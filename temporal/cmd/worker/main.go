// Command temporal-worker runs an agent-loop flow worker on Temporal.
//
//	go run ./cmd/worker -config agent-loop.yaml -flow tf-gen -address localhost:7233
//
// The worker owns three things: the runtime.Loop (models, tools, flows), the
// Temporal worker, and the activity that executes a whole flow.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/runtime"
	agentlooptemporal "github.com/corningma/agent-loop/temporal"
	"github.com/corningma/agent-loop/tool"
	toolbuiltin "github.com/corningma/agent-loop/tool/builtin"
	"go.temporal.io/sdk/client"
	temporalworker "go.temporal.io/sdk/worker"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("temporal-worker", flag.ContinueOnError)
	configPath := fs.String("config", "", "agent-loop config file")
	address := fs.String("address", "localhost:7233", "Temporal frontend address")
	namespace := fs.String("namespace", "default", "Temporal namespace")
	taskQueue := fs.String("task-queue", agentlooptemporal.TaskQueue, "Temporal task queue")
	workspace := fs.String("workspace", "", "workspace root for fs tools (defaults to the config dir)")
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

	root := *workspace
	if root == "" {
		root = cfg.Root
	}

	// The flows must be registered on the worker that runs the activity: the
	// activity looks them up by name from this process's registry.
	loop, err := runtime.Build(runtime.BuildOptions{
		Config: cfg,
		Builtins: &toolbuiltin.Options{
			WorkspaceRoot: root,
			Control:       true,
			Scratchpad:    true,
		},
		Tools: []*tool.Registered{},
	})
	if err != nil {
		return err
	}
	defer loop.Close()

	// Register your flow definitions here, e.g.:
	//   Flows: []*flow.Definition{BuildTFGenFlow("tf-gen", req)}
	if len(loop.Flows.Names()) == 0 {
		return fmt.Errorf("no flows registered; add Flows: []*flow.Definition{...} to runtime.BuildOptions")
	}
	fmt.Printf("flows registered: %v\n", loop.Flows.Names())

	c, err := client.Dial(client.Options{
		HostPort:  *address,
		Namespace: *namespace,
	})
	if err != nil {
		return fmt.Errorf("dial temporal %s: %w", *address, err)
	}
	defer c.Close()

	w := temporalworker.New(c, *taskQueue, temporalworker.Options{
		// The activity runs an entire flow, so concurrency is bounded by how many
		// concurrent flow runs you want on this box.
		MaxConcurrentActivityExecutionSize: 4,
	})

	acts := &agentlooptemporal.Activities{
		Loop: loop,
		// Human approval: wire a real channel. The default denies rather than
		// blocking a worker slot, which is the safe failure mode.
		Approver: func(ctx context.Context, question string) (bool, error) {
			fmt.Fprintf(os.Stderr, "[approval requested] %s\n", question)
			return false, core.NewError(core.CodeToolDenied,
				"no approval channel configured; answer via your operator tooling")
		},
	}
	agentlooptemporal.RegisterWorker(w, acts)

	if err := w.Start(); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	fmt.Printf("temporal worker listening on %s (queue %s)\n", *address, *taskQueue)

	// Graceful shutdown: let in-flight activities finish their current attempt.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	fmt.Println("shutting down...")
	w.Stop()

	// Give in-flight heartbeats a moment to settle before the process exits.
	time.Sleep(500 * time.Millisecond)
	return nil
}
