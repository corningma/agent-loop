package flow_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/flow"
	"github.com/enterprise/agentloop/runner"
)

func newCtx(t *testing.T) *flow.Context {
	t.Helper()
	return &flow.Context{
		Ctx:     context.Background(),
		RunID:   "test",
		Outputs: map[string]any{},
		State:   map[string]any{},
		Logger:  core.NopLogger{},
		Config:  map[string]any{},
		CallAgent: func(ctx context.Context, agentID, message string, inputs map[string]any) (*runner.Result, error) {
			return &runner.Result{Status: runner.StatusCompleted, Output: agentID + "|" + message}, nil
		},
		CallTool: func(ctx context.Context, name string, args map[string]any) (any, string, error) {
			return map[string]any{"tool": name, "args": args}, name, nil
		},
	}
}

func runFlow(t *testing.T, def *flow.Definition, input map[string]any) (*flow.RunResult, error) {
	t.Helper()
	registry := flow.NewRegistry()
	if err := registry.Register(def); err != nil {
		t.Fatalf("register: %v", err)
	}
	exec := flow.NewExecutor(registry)
	return exec.Run(newCtx(t), def.Name, flow.RunInput{RunID: "r1", Input: input})
}

func TestValidateRejectsUnknownEntry(t *testing.T) {
	err := flow.Validate(&flow.Definition{Name: "f", Entry: "missing"})
	if err == nil || !strings.Contains(err.Error(), "entry node") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsUnknownEdge(t *testing.T) {
	err := flow.Validate(&flow.Definition{
		Name:  "f",
		Entry: "a",
		Nodes: []*flow.Node{flow.TransformNode("a", func(any, *flow.Context) (any, error) { return nil, nil })},
	})
	if err != nil {
		t.Fatalf("single node should be valid: %v", err)
	}

	def := &flow.Definition{
		Name:  "f",
		Entry: "a",
		Nodes: []*flow.Node{flow.TransformNode("a", func(any, *flow.Context) (any, error) { return nil, nil })},
	}
	def.Nodes[0].Next = "ghost"
	if err := flow.Validate(def); err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRejectsDuplicateIDs(t *testing.T) {
	err := flow.Validate(&flow.Definition{
		Name:  "f",
		Entry: "a",
		Nodes: []*flow.Node{
			flow.TransformNode("a", func(any, *flow.Context) (any, error) { return nil, nil }),
			flow.TransformNode("a", func(any, *flow.Context) (any, error) { return nil, nil }),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate node id") {
		t.Fatalf("err = %v", err)
	}
}

func TestLinearFlowThreadsTemplates(t *testing.T) {
	def := &flow.Definition{
		Name:  "linear",
		Entry: "extract",
		Nodes: flow.Seq(
			flow.TransformNode("extract", func(prev any, ctx *flow.Context) (any, error) {
				input, _ := prev.(map[string]any)
				return map[string]any{"category": "billing", "message": input["message"]}, nil
			}),
			flow.AgentNode("classify", "classifier", "Classify: ${outputs.extract.category} / ${input.message}"),
		),
	}

	res, err := runFlow(t, def, map[string]any{"message": "hello"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	want := "classifier|Classify: billing / hello"
	if res.Result != want {
		t.Errorf("result = %q, want %q", res.Result, want)
	}
}

func TestBranchRoutesToMatchingNode(t *testing.T) {
	def := &flow.Definition{
		Name:  "branching",
		Entry: "decide",
		Nodes: []*flow.Node{
			flow.BranchNode("decide", []flow.Route{
				{
					To: "big",
					When: func(prev any, ctx *flow.Context) bool {
						v, _ := prev.(map[string]any)
						n, _ := v["v"].(int)
						return n > 10
					},
				},
			}, "small"),
			flow.TransformNode("big", func(any, *flow.Context) (any, error) { return "BIG", nil }),
			flow.TransformNode("small", func(any, *flow.Context) (any, error) { return "SMALL", nil }),
		},
	}

	res, err := runFlow(t, def, map[string]any{"v": 50})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Result != "BIG" {
		t.Errorf("result = %v", res.Result)
	}

	res, err = runFlow(t, def, map[string]any{"v": 1})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Result != "SMALL" {
		t.Errorf("result = %v", res.Result)
	}
}

func TestNodeRetryThenSuccess(t *testing.T) {
	var attempts int32
	def := &flow.Definition{
		Name:  "retrying",
		Entry: "flaky",
		Retry: &core.RetryPolicy{Attempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond},
		Nodes: []*flow.Node{
			flow.TransformNode("flaky", func(any, *flow.Context) (any, error) {
				if atomic.AddInt32(&attempts, 1) < 3 {
					return nil, core.NewError(core.CodeProviderError, "transient").WithRetryable(true)
				}
				return "ok after retries", nil
			}),
		},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" || res.Result != "ok after retries" {
		t.Fatalf("status = %s result = %v", res.Status, res.Result)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d", attempts)
	}
}

func TestOnErrorNextRecovers(t *testing.T) {
	def := &flow.Definition{
		Name:  "recovering",
		Entry: "risky",
		Nodes: []*flow.Node{
			{
				ID:   "risky",
				Kind: flow.KindTransform,
				Run: func(*flow.Context) (any, error) {
					return nil, core.NewError(core.CodeToolExecutionError, "nope")
				},
				OnErrorNext: "fallback",
			},
			flow.TransformNode("fallback", func(any, *flow.Context) (any, error) { return "used fallback", nil }),
		},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s", res.Status)
	}
	if res.Result != "used fallback" {
		t.Errorf("result = %v", res.Result)
	}
	if res.Trace[0].Status != flow.TraceError {
		t.Errorf("first trace status = %s", res.Trace[0].Status)
	}
}

func TestFailureWithoutRecoveryFailsFlow(t *testing.T) {
	def := &flow.Definition{
		Name:  "failing",
		Entry: "boom",
		Nodes: []*flow.Node{{
			ID:   "boom",
			Kind: flow.KindTransform,
			Run: func(*flow.Context) (any, error) {
				return nil, core.NewError(core.CodeInternal, "exploded")
			},
		}},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "failed" {
		t.Fatalf("status = %s", res.Status)
	}
	if res.Error == nil || res.Error.Code != string(core.CodeFlowNodeFailed) {
		t.Fatalf("error = %+v", res.Error)
	}
	if !strings.Contains(res.Error.Message, "exploded") {
		t.Errorf("message = %q", res.Error.Message)
	}
}

func TestParallelCollectsBranchOutputs(t *testing.T) {
	def := &flow.Definition{
		Name:  "fan-out",
		Entry: "fan",
		Nodes: []*flow.Node{
			flow.ParallelNode("fan", "all",
				flow.TransformNode("a", func(any, *flow.Context) (any, error) { return "A", nil }),
				flow.TransformNode("b", func(any, *flow.Context) (any, error) { return "B", nil }),
			),
		},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("result type = %T", res.Result)
	}
	if got["a"] != "A" || got["b"] != "B" {
		t.Errorf("result = %v", got)
	}
	if res.Outputs["a"] != "A" {
		t.Error("branch outputs must be addressable by branch id")
	}
}

func TestParallelAnyModeToleratesPartialFailure(t *testing.T) {
	def := &flow.Definition{
		Name:  "fan-out-any",
		Entry: "fan",
		Nodes: []*flow.Node{
			flow.ParallelNode("fan", "any",
				flow.TransformNode("ok", func(any, *flow.Context) (any, error) { return "fine", nil }),
				flow.TransformNode("bad", func(any, *flow.Context) (any, error) {
					return nil, core.NewError(core.CodeInternal, "branch failed")
				}),
			),
		},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("mode=any should tolerate a partial failure, got %s", res.Status)
	}
}

func TestMapIteratesItems(t *testing.T) {
	def := &flow.Definition{
		Name:  "mapping",
		Entry: "each",
		Nodes: []*flow.Node{
			flow.MapNode("each",
				func(ctx *flow.Context) []any { return []any{1, 2, 3} },
				flow.TransformNode("double", func(prev any, ctx *flow.Context) (any, error) {
					n, _ := prev.(int)
					return n * 2, nil
				}),
				2,
			),
		},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	items, ok := res.Result.([]any)
	if !ok {
		t.Fatalf("result type = %T", res.Result)
	}
	if len(items) != 3 || items[0] != 2 || items[2] != 6 {
		t.Errorf("result = %v", items)
	}
}

func TestLoopStopsOnPredicate(t *testing.T) {
	def := &flow.Definition{
		Name:  "looping",
		Entry: "seed",
		Nodes: flow.Seq(
			flow.TransformNode("seed", func(any, *flow.Context) (any, error) { return 0, nil }),
			flow.LoopNode("grow", 10,
				func(last any, ctx *flow.Context) bool {
					n, _ := last.(int)
					return n < 5
				},
				flow.TransformNode("inc", func(prev any, ctx *flow.Context) (any, error) {
					n, _ := prev.(int)
					return n + 2, nil
				}),
			),
		),
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Result != 6 {
		t.Errorf("result = %v", res.Result)
	}
}

func TestSubflowSharesStateAndOutputs(t *testing.T) {
	child := &flow.Definition{
		Name:  "child",
		Entry: "c",
		Nodes: []*flow.Node{
			flow.TransformNode("c", func(prev any, ctx *flow.Context) (any, error) {
				return fmt.Sprintf("child saw:%v", prev), nil
			}),
		},
	}
	parent := &flow.Definition{
		Name:  "parent",
		Entry: "sub",
		Nodes: []*flow.Node{
			{
				ID:       "sub",
				Kind:     flow.KindSubflow,
				Flow:     "child",
				SubInput: func(ctx *flow.Context) map[string]any { return map[string]any{"passed": "yes"} },
			},
		},
	}

	registry := flow.NewRegistry()
	registry.Register(child)
	registry.Register(parent)
	exec := flow.NewExecutor(registry)
	res, err := exec.Run(newCtx(t), "parent", flow.RunInput{RunID: "r", Input: map[string]any{}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s (%+v)", res.Status, res.Error)
	}
	if got, _ := res.Result.(string); !strings.Contains(got, "passed") {
		t.Errorf("result = %v", res.Result)
	}
}

func TestCycleGuardStopsRunawayFlow(t *testing.T) {
	def := &flow.Definition{
		Name:  "cycle",
		Entry: "a",
		Nodes: []*flow.Node{
			{
				ID:   "a",
				Kind: flow.KindTransform,
				Run:  func(ctx *flow.Context) (any, error) { return 1, nil },
				Next: "a",
			},
		},
		MaxSteps: 5,
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "failed" {
		t.Fatalf("status = %s", res.Status)
	}
	if !strings.Contains(res.Error.Message, "node transitions") {
		t.Errorf("message = %q", res.Error.Message)
	}
}

func TestApprovalRequiresApprover(t *testing.T) {
	def := &flow.Definition{
		Name:  "approval",
		Entry: "gate",
		Nodes: []*flow.Node{flow.ApprovalNode("gate", "ship it?", "")},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "failed" {
		t.Fatalf("status = %s", res.Status)
	}
	if !strings.Contains(res.Error.Message, "human approver") {
		t.Errorf("message = %q", res.Error.Message)
	}
}

func TestApprovalDenyRoutesToOnDeny(t *testing.T) {
	def := &flow.Definition{
		Name:  "approval-deny",
		Entry: "gate",
		Nodes: []*flow.Node{
			flow.ApprovalNode("gate", "ship it?", "rejected"),
			{
				ID:   "rejected",
				Kind: flow.KindTransform,
				Run:  func(ctx *flow.Context) (any, error) { return "rejected path", nil },
			},
		},
	}

	registry := flow.NewRegistry()
	registry.Register(def)
	ctx := newCtx(t)
	ctx.Approve = func(context.Context, string) (bool, error) { return false, nil }

	res, err := flow.NewExecutor(registry).Run(ctx, def.Name, flow.RunInput{RunID: "r", Input: map[string]any{}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Result != "rejected path" {
		t.Errorf("result = %v", res.Result)
	}
}

func TestMissingTemplateReferenceFailsLoudly(t *testing.T) {
	def := &flow.Definition{
		Name:  "drift",
		Entry: "a",
		Nodes: []*flow.Node{flow.AgentNode("a", "writer", "use ${outputs.nope.value}")},
	}

	res, err := runFlow(t, def, map[string]any{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != "failed" {
		t.Fatalf("status = %s", res.Status)
	}
	if !strings.Contains(res.Error.Message, "unresolved template reference") {
		t.Errorf("message = %q", res.Error.Message)
	}
}

func TestTemplateRendersNestedPaths(t *testing.T) {
	text, missing := flow.RenderTemplate("a=${input.x} b=${outputs.n.id}", flow.TemplateScope{
		Input:   map[string]any{"x": 1},
		Outputs: map[string]any{"n": map[string]any{"id": "N1"}},
	})
	if text != "a=1 b=N1" {
		t.Errorf("text = %q", text)
	}
	if len(missing) != 0 {
		t.Errorf("missing = %v", missing)
	}
}
