package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
	"github.com/enterprise/agentloop/internaltest"
	"github.com/enterprise/agentloop/model/providers"
	"github.com/enterprise/agentloop/runtime"
)

// ---------------------------------------------------------------------------
// The point of these tests: a complete business flow must be expressible in
// YAML alone. If any of these needs Go, the declarative layer is not done.
// ---------------------------------------------------------------------------

func pipelineConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{
		Path:               writeTempYAML(t, yaml),
		ApplyEnvOverrides:  false,
		ResolvePromptFiles: false,
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func writeTempYAML(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-loop.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func buildFromConfig(t *testing.T, cfg *config.Config) *runtime.Loop {
	t.Helper()
	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	t.Cleanup(func() { _ = loop.Close() })
	return loop
}

// TestPipelineRunsEntirelyFromYAML is the headline capability: branch + compute
// + loop + approval driven by config, no Go closures for the business logic.
func TestPipelineRunsEntirelyFromYAML(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
agents:
  - id: a
    model: m
    tools: [finish]
defaults:
  model: m
pipelines:
  - name: demo
    entry: seed
    nodes:
      - id: seed
        kind: compute
        set:
          level: '"high"'
          retries: '3'
        next: route

      - id: route
        kind: branch
        routes:
          - when: 'state.level == "high"'
            to: escalate
          - when: 'state.level == "low"'
            to: relax
        else: relax

      - id: escalate
        kind: compute
        set:
          action: '"paged"'
        next: done

      - id: relax
        kind: compute
        set:
          action: '"ok"'
        next: done

      - id: done
        kind: compute
        set:
          finished: 'true'
`)
	loop := buildFromConfig(t, cfg)

	res, err := loop.RunFlow(context.Background(), "demo", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	final, _ := res.Result.(map[string]any)
	if final["finished"] != true {
		t.Fatalf("expected the compute node to run, got %v", final)
	}
	// The branch must have taken the high-risk arm.
	esc, ok := res.Outputs["escalate"].(map[string]any)
	if !ok {
		t.Fatalf("branch did not route to escalate; outputs=%v", res.Outputs)
	}
	if esc["action"] != "paged" {
		t.Fatalf("escalate ran with %v", esc)
	}
}

// TestPipelineLoopCountsDown proves `while:` works with live state.
func TestPipelineLoopCountsDown(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: loopdemo
    entry: init
    nodes:
      - id: init
        kind: compute
        set:
          n: '0'
        next: spin
      - id: spin
        kind: loop
        maxIterations: 5
        while: 'state.n < 3'
        body:
          id: tick
          kind: compute
          set:
            n: 'state.n + 1'
`)
	loop := buildFromConfig(t, cfg)

	res, err := loop.RunFlow(context.Background(), "loopdemo", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	// The loop output is the last body output: n must be 3 when while turned false.
	last, _ := res.Outputs["spin"].(map[string]any)
	if last["n"] != 3 {
		t.Fatalf("loop stopped at n=%v, want 3", last["n"])
	}
}

// TestPipelineApprovalIsDeclarative: a human gate must be expressible in YAML,
// and its question must render from state.
func TestPipelineApprovalIsDeclarative(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: gated
    entry: seed
    nodes:
      - id: seed
        kind: compute
        set:
          branch: '"release/x"'
        next: approve
      - id: approve
        kind: approval
        question: "ship ${state.branch}?"
        onDeny: rejected
        next: shipped
      - id: shipped
        kind: compute
        set:
          status: '"shipped"'
      - id: rejected
        kind: compute
        set:
          status: '"rejected"'
`)
	loop := buildFromConfig(t, cfg)

	var asked string
	res, err := loop.RunFlow(context.Background(), "gated", map[string]any{}, runtime.FlowOptions{
		Approver: func(_ context.Context, q string) (bool, error) {
			asked = q
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(asked, "release/x") {
		t.Fatalf("approval question did not render state: %q", asked)
	}
	final, _ := res.Result.(map[string]any)
	if final["status"] != "shipped" {
		t.Fatalf("expected shipped, got %v", final)
	}
}

// TestPipelineGoActionIsTheEscapeHatch: logic that cannot be declarative stays
// in Go, but the graph still comes from YAML.
func TestPipelineGoActionIsTheEscapeHatch(t *testing.T) {
	const action = "test-pipeline-action"
	flow.RegisterAction(action, func(ctx *flow.Context) (any, error) {
		return map[string]any{"computed": "by-go", "input": ctx.Input["x"]}, nil
	})
	t.Cleanup(func() { flow.UnregisterAction(action) })

	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: goaction
    entry: hook
    nodes:
      - id: hook
        kind: go
        action: `+action+`
`)
	loop := buildFromConfig(t, cfg)

	res, err := loop.RunFlow(context.Background(), "goaction", map[string]any{"x": "42"}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	final, _ := res.Result.(map[string]any)
	if final["computed"] != "by-go" {
		t.Fatalf("go action did not run: %v", final)
	}
}

// TestUnregisteredGoActionFailsAtBuild: a typo in `action:` must fail when the
// pipeline is compiled, not when execution reaches that node.
func TestUnregisteredGoActionFailsAtBuild(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: broken
    entry: n
    nodes:
      - id: n
        kind: go
        action: definitely-not-registered
`)
	h := internaltest.New(t, internaltest.Options{})
	_, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err == nil {
		t.Fatal("expected build to fail for an unregistered action")
	}
	if !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("error should name the problem: %v", err)
	}
}

// TestInvalidExpressionFailsAtLoad: a typo in `when:` must be a load error.
func TestInvalidExpressionFailsAtLoad(t *testing.T) {
	path := writeTempYAML(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
defaults:
  model: m
pipelines:
  - name: bad
    entry: n
    nodes:
      - id: n
        kind: compute
        when: 'state.x == '
        set:
          y: '1'
`)
	_, err := config.Load(config.LoadOptions{Path: path})
	if err == nil {
		t.Fatal("expected a load error for an invalid expression")
	}
	if !strings.Contains(err.Error(), "expression") {
		t.Fatalf("error should mention the expression: %v", err)
	}
}

// TestDeprecatedFlowsFieldFailsLoudly: `flows:` used to be silently ignored.
func TestDeprecatedFlowsFieldFailsLoudly(t *testing.T) {
	path := writeTempYAML(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
defaults:
  model: m
flows: [some-flow]
`)
	_, err := config.Load(config.LoadOptions{Path: path})
	if err == nil {
		t.Fatal("expected an error for the deprecated `flows` field")
	}
	if !strings.Contains(err.Error(), "pipelines") {
		t.Fatalf("error should point at `pipelines`: %v", err)
	}
}

// TestPipelineDanglingNextIsRejected: a reference to a node that does not exist.
func TestPipelineDanglingNextIsRejected(t *testing.T) {
	path := writeTempYAML(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
defaults:
  model: m
pipelines:
  - name: dangling
    entry: a
    nodes:
      - id: a
        kind: compute
        set: { x: '1' }
        next: does-not-exist
`)
	_, err := config.Load(config.LoadOptions{Path: path})
	if err == nil {
		t.Fatal("expected a dangling-reference error")
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("error should name the bad target: %v", err)
	}
}

// TestPipelineTimeoutAndRetryAreConfigurable checks the per-node knobs.
func TestPipelineTimeoutAndRetryAreConfigurable(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: m
pipelines:
  - name: knobs
    entry: n
    retry: { attempts: 5, base: 10ms }
    nodes:
      - id: n
        kind: compute
        timeout: 30s
        retry: { attempts: 2, base: 5ms }
        set: { ok: 'true' }
`)
	defs, err := runtime.CompilePipelines(cfg.Pipelines)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if len(defs) != 1 {
		t.Fatalf("got %d defs", len(defs))
	}
	def := defs[0]
	if def.Retry == nil || def.Retry.Attempts != 5 {
		t.Fatalf("flow retry not applied: %+v", def.Retry)
	}
	n := def.Nodes[0]
	if time.Duration(n.Timeout) != 30*time.Second {
		t.Fatalf("node timeout = %v, want 30s", time.Duration(n.Timeout))
	}
	if n.Retry == nil || n.Retry.Attempts != 2 {
		t.Fatalf("node retry not applied: %+v", n.Retry)
	}
}

// TestNodeModelOverride picks a different model per node. This is what lets one
// agent be cheap where it classifies and strong where it composes, without
// defining a second agent.
func TestNodeModelOverride(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: cheap
    model: mock-cheap
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
  - id: strong
    model: mock-strong
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: cheap
agents:
  - id: generalist
    model: cheap
    tools: [finish]
pipelines:
  - name: mixed
    entry: a
    nodes:
      - id: a
        kind: agent
        agent: generalist
        model: strong
        prompt: "compose something"
`)
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{
			{Match: "compose", Reply: "done"},
		},
	})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	res, err := loop.RunFlow(context.Background(), "mixed", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}

	// The model actually used must be the overridden one, not the agent default.
	reqs := h.Provider.Requests()
	if len(reqs) == 0 {
		t.Fatal("no model request recorded")
	}
	if reqs[0].Model.Model != "mock-strong" {
		t.Fatalf("model = %q, want mock-strong (node override)", reqs[0].Model.Model)
	}
}

// TestUnknownNodeModelFailsTheNode: a typo in `model:` must name the typo and
// list the known models, not surface as a provider error deep in a run.
func TestUnknownNodeModelFailsTheNode(t *testing.T) {
	cfg := pipelineConfig(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: cheap
    model: mock-cheap
    provider: mock
    contextWindow: 32000
    maxOutputTokens: 1024
defaults:
  model: cheap
agents:
  - id: generalist
    model: cheap
    tools: [finish]
pipelines:
  - name: broken
    entry: a
    nodes:
      - id: a
        kind: agent
        agent: generalist
        model: no-such-model
        prompt: "x"
`)
	h := internaltest.New(t, internaltest.Options{})
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Providers: registryWith(h.Provider),
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	defer loop.Close()

	res, err := loop.RunFlow(context.Background(), "broken", map[string]any{}, runtime.FlowOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status == "completed" {
		t.Fatal("an unknown model override must fail")
	}
	msg := ""
	if res.Error != nil {
		msg = res.Error.Message
	}
	if !strings.Contains(msg, "no-such-model") || !strings.Contains(msg, "known") {
		t.Fatalf("error should name the model and list known ones, got %q", msg)
	}
}

// TestModelIsRejectedOnNonAgentNodes: silently ignoring `model:` on a compute
// node would let an operator believe they changed the model.
func TestModelIsRejectedOnNonAgentNodes(t *testing.T) {
	path := writeTempYAML(t, `
version: 1
providers:
  mock: { kind: mock }
models:
  - id: m
    model: mock-1
    provider: mock
defaults:
  model: m
pipelines:
  - name: bad
    entry: c
    nodes:
      - id: c
        kind: compute
        model: m
        set: { x: '1' }
`)
	_, err := config.Load(config.LoadOptions{Path: path})
	if err == nil {
		t.Fatal("expected a validation error for model on a compute node")
	}
	if !strings.Contains(err.Error(), "only valid on kind: agent") {
		t.Fatalf("error should explain the restriction: %v", err)
	}
}
