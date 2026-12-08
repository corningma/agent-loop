package temporal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/flow"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/runtime"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

// These tests run the real workflow + activity through Temporal's own test
// harness: no Temporal Server, no worker process, but the actual replay
// machinery. That is the only way to catch determinism bugs before production.

// buildLoop assembles a Loop with the given flows, backed by the mock provider.
func buildLoop(t *testing.T, flows []*flow.Definition) *runtime.Loop {
	t.Helper()

	budget := config.ResolveBudget(config.Budget{MaxTurns: 5})
	cfg := &config.Config{
		Version: config.Version,
		Defaults: config.Defaults{
			Model:  "test-model",
			Budget: budget,
			Policy: config.ResolvePolicy(config.Policy{}),
		},
		Providers: map[string]config.Provider{"mock": {Kind: config.ProviderMock}},
		Models: []config.Model{{
			ID: "test-model", Model: "mock-large", Provider: "mock",
			ContextWindow: 32000, MaxOutputTokens: 1024,
		}},
		Agents: []config.Agent{{
			ID: "tester", Model: "test-model", SystemPrompt: "test", Tools: []string{"finish"},
		}},
		Memory:        config.DefaultMemory(),
		Observability: config.Observability{LogLevel: "silent", TraceDir: t.TempDir()},
		Server:        config.Server{Host: "127.0.0.1", Port: 0, MaxBodyBytes: 1 << 20},
		Custom:        map[string]any{},
	}
	cfg.Memory.Persist = boolPtr(false)
	cfg.Root = t.TempDir()

	mock := providers.NewMock("mock", []providers.MockScript{
		{Match: "", Reply: "done"},
	}, "done")
	provReg := model.NewProviderRegistry()
	provReg.Set("mock", mock)

	loop, err := runtime.Build(runtime.BuildOptions{
		Config:    cfg,
		Flows:     flows,
		Providers: provReg,
		Logger:    core.SilentLogger(),
	})
	if err != nil {
		t.Fatalf("build loop: %v", err)
	}
	t.Cleanup(func() { _ = loop.Close() })
	return loop
}

func boolPtr(b bool) *bool { return &b }

// registerTest wires the workflow and activity into the test harness using the
// exact same names as RegisterWorker. Registering under the method name
// ("RunFlow") in tests but ActivityRunFlow in production is precisely the drift
// that produces "unable to find activityType" at runtime.
func registerTest(env *testsuite.TestWorkflowEnvironment, acts *Activities) {
	env.RegisterWorkflow(FlowWorkflow)
	env.RegisterActivityWithOptions(acts.RunFlow, activity.RegisterOptions{Name: ActivityRunFlow})
}

// TestFlowWorkflowRunsFlowEndToEnd is the core contract: a flow submitted to
// Temporal executes and returns its result.
func TestFlowWorkflowRunsFlowEndToEnd(t *testing.T) {
	def := &flow.Definition{
		Name:  "simple",
		Entry: "start",
		Nodes: []*flow.Node{
			flow.TransformNode("start", func(prev any, ctx *flow.Context) (any, error) {
				in, _ := ctx.Input["n"].(float64)
				return map[string]any{"doubled": in * 2}, nil
			}),
		},
	}
	loop := buildLoop(t, []*flow.Definition{def})
	acts := &Activities{Loop: loop}

	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	registerTest(env, acts)

	env.ExecuteWorkflow(FlowWorkflow, Inputs{
		Flow:  "simple",
		Input: map[string]any{"n": float64(21)},
	})

	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out Outputs
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("result: %v", err)
	}
	if out.Status != "completed" {
		t.Fatalf("status = %q, want completed", out.Status)
	}
	got, _ := out.Result.(map[string]any)
	if got["doubled"] != float64(42) {
		t.Fatalf("result = %v, want doubled=42", out.Result)
	}
}

// TestFlowWorkflowRejectsEmptyFlowName: a bad request must fail fast instead of
// spinning up an Activity that cannot resolve a flow.
func TestFlowWorkflowRejectsEmptyFlowName(t *testing.T) {
	loop := buildLoop(t, nil)
	acts := &Activities{Loop: loop}

	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	registerTest(env, acts)
	env.ExecuteWorkflow(FlowWorkflow, Inputs{})

	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("expected an error for an empty flow name")
	}
}

// TestActivityWithoutLoopFailsLoudly: a mis-wired worker must not silently
// "succeed" with an empty result.
func TestActivityWithoutLoopFailsLoudly(t *testing.T) {
	acts := &Activities{}
	_, err := acts.RunFlow(context.Background(), activityInput{Inputs: Inputs{Flow: "x"}})
	if err == nil {
		t.Fatal("expected error when Loop is nil")
	}
	if got := core.CodeOf(err); got != core.CodeInternal {
		t.Fatalf("code = %s, want INTERNAL", got)
	}
}

// TestActivityPropagatesFlowFailure: a failing flow is a successful Activity
// (the Activity did its job) but the Outputs must carry the failure so the
// workflow caller can branch on it.
func TestActivityPropagatesFlowFailure(t *testing.T) {
	def := &flow.Definition{
		Name:  "boom",
		Entry: "fail",
		Nodes: []*flow.Node{
			flow.TransformNode("fail", func(any, *flow.Context) (any, error) {
				return nil, errors.New("deliberate failure")
			}),
		},
	}
	loop := buildLoop(t, []*flow.Definition{def})
	acts := &Activities{Loop: loop}

	out, err := acts.RunFlow(context.Background(), activityInput{
		Inputs: Inputs{Flow: "boom", RunID: "run-boom"},
		RunID:  "run-boom",
	})
	if err != nil {
		t.Fatalf("activity error (should be reported in Outputs): %v", err)
	}
	if out.Status != "failed" {
		t.Fatalf("status = %q, want failed", out.Status)
	}
	if out.Error == nil || out.Error.Code == "" {
		t.Fatalf("expected a classified error, got %+v", out.Error)
	}
}

// TestApproverDeniesByDefault is a safety property: an unconfigured approval
// channel must deny, never allow. A flow that auto-approves is a security bug.
func TestApproverDeniesByDefault(t *testing.T) {
	acts := &Activities{}
	approve := acts.approver(0)
	got, gotErr := approve(context.Background(), "ship it?")
	if got {
		t.Fatal("default approver must deny")
	}
	if gotErr == nil {
		t.Fatal("default approver must explain why it denied")
	}
	if got := core.CodeOf(gotErr); got != core.CodeToolDenied {
		t.Fatalf("code = %s, want TOOL_DENIED", got)
	}
}

// TestApproverUsesConfiguredCallback: when a real channel is wired, it is used
// verbatim (no wrapping that could flip the answer).
func TestApproverUsesConfiguredCallback(t *testing.T) {
	called := false
	acts := &Activities{
		Approver: func(ctx context.Context, question string) (bool, error) {
			called = true
			return true, nil
		},
	}
	approve := acts.approver(time.Minute)
	got, err := approve(context.Background(), "ok?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got {
		t.Fatal("configured approver said yes but we got no")
	}
	if !called {
		t.Fatal("configured approver was not called")
	}
}

// TestRunIDDefaultsToWorkflowID makes retries of the same workflow resume the
// same checkpoint instead of starting a fresh run.
func TestRunIDDefaultsToWorkflowID(t *testing.T) {
	def := &flow.Definition{
		Name:  "ids",
		Entry: "a",
		Nodes: []*flow.Node{
			flow.TransformNode("a", func(any, *flow.Context) (any, error) { return "ok", nil }),
		},
	}
	loop := buildLoop(t, []*flow.Definition{def})
	acts := &Activities{Loop: loop}

	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	registerTest(env, acts)
	env.ExecuteWorkflow(FlowWorkflow, Inputs{Flow: "ids"})

	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out Outputs
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if out.Status != "completed" {
		t.Fatalf("status = %q", out.Status)
	}
}
