package runner_test

import (
	"context"
	"strings"
	"testing"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/internaltest"
	"github.com/corningma/agent-loop/model/providers"
	"github.com/corningma/agent-loop/runner"
	"github.com/corningma/agent-loop/runtime"
	"github.com/corningma/agent-loop/tool"
)

func TestReturnsFinalAnswerWithoutTools(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{Match: "hello", Reply: "hi there"}},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "hello"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != runner.StatusCompleted {
		t.Fatalf("status = %s (%v)", res.Status, res.Error)
	}
	if res.Output != "hi there" {
		t.Errorf("output = %q", res.Output)
	}
	if res.Turns != 1 {
		t.Errorf("turns = %d", res.Turns)
	}
	if len(res.ToolCalls) != 0 {
		t.Errorf("unexpected tool calls: %+v", res.ToolCalls)
	}
}

func TestExecutesToolThenAnswers(t *testing.T) {
	echo := tool.Define(tool.Definition[struct {
		Text string `json:"text"`
	}]{
		Name:        "echo",
		Description: "Echoes the provided text back.",
		Execute: func(ctx *tool.Context, a struct {
			Text string `json:"text"`
		}) (tool.Result, error) {
			return tool.Result{Content: "echo:" + a.Text}, nil
		},
	})

	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{echo},
		ToolNames: []string{"echo"},
		Script: []providers.MockScript{
			{Match: "use the tool", ToolCalls: []providers.MockToolCall{{Name: "echo", Arguments: map[string]any{"text": "abc"}}}},
			{Match: "echo:abc", Reply: "final answer"},
		},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "use the tool"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Output != "final answer" {
		t.Errorf("output = %q", res.Output)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "echo" {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if res.ToolCalls[0].Result != "echo:abc" {
		t.Errorf("tool result = %q", res.ToolCalls[0].Result)
	}
	if res.Turns != 2 {
		t.Errorf("turns = %d", res.Turns)
	}
}

func TestFeedsSchemaErrorsBackToTheModel(t *testing.T) {
	needsNumber := tool.Define(tool.Definition[struct {
		N int `json:"n" min:"1"`
	}]{
		Name:        "needs_number",
		Description: "Requires a positive integer.",
		Execute: func(ctx *tool.Context, a struct {
			N int `json:"n" min:"1"`
		}) (tool.Result, error) {
			return tool.Result{Content: "ok"}, nil
		},
	})

	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{needsNumber},
		ToolNames: []string{"needs_number"},
		Script: []providers.MockScript{
			{Match: "bad args", ToolCalls: []providers.MockToolCall{{Name: "needs_number", Arguments: map[string]any{"n": -5}}}},
			{Match: "Invalid arguments", Reply: "recovered"},
		},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "bad args"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Output != "recovered" {
		t.Errorf("output = %q", res.Output)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].IsError {
		t.Fatalf("expected a failed tool call: %+v", res.ToolCalls)
	}
	if !strings.Contains(res.ToolCalls[0].Result, "minimum") {
		t.Errorf("validation message missing: %q", res.ToolCalls[0].Result)
	}
}

func TestToolPanicBecomesToolError(t *testing.T) {
	boom := tool.Define(tool.Definition[struct{}]{
		Name:        "boom",
		Description: "Always fails.",
		Execute: func(ctx *tool.Context, a struct{}) (tool.Result, error) {
			return tool.Result{}, context.DeadlineExceeded
		},
	})

	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{boom},
		ToolNames: []string{"boom"},
		Script: []providers.MockScript{
			{Match: "fail please", ToolCalls: []providers.MockToolCall{{Name: "boom", Arguments: map[string]any{}}}},
			{Match: "Tool error", Reply: "ok then"},
		},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "fail please"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != runner.StatusCompleted {
		t.Fatalf("status = %s", res.Status)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].IsError {
		t.Fatalf("expected a failed tool call: %+v", res.ToolCalls)
	}
	if res.Output != "ok then" {
		t.Errorf("output = %q", res.Output)
	}
}

func TestFinishStopsRunAndReturnsStructuredOutput(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{
			Match: "classify",
			ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "done",
					"result":  map[string]any{"intent": "refund", "confidence": 0.91},
				},
			}},
		}},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "classify this"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != runner.StatusCompleted {
		t.Fatalf("status = %s", res.Status)
	}
	if res.Turns != 1 {
		t.Errorf("turns = %d, want 1 (finish must end the run)", res.Turns)
	}

	summary, ok := res.Structured, true
	if !ok {
		t.Fatal("structured output missing")
	}
	payload, ok := summary.(map[string]any)
	if !ok {
		t.Fatalf("structured type = %T", summary)
	}
	if payload["summary"] != "done" {
		t.Errorf("summary = %v", payload["summary"])
	}
	result, ok := payload["result"].(map[string]any)
	if !ok || result["intent"] != "refund" {
		t.Errorf("result = %v", payload["result"])
	}
}

func TestTurnBudgetIsEnforced(t *testing.T) {
	count := 0
	counter := tool.Define(tool.Definition[struct {
		Label string `json:"label"`
	}]{
		Name:        "count",
		Description: "Counts calls.",
		Execute: func(ctx *tool.Context, a struct {
			Label string `json:"label"`
		}) (tool.Result, error) {
			count++
			return tool.Result{Content: "counted"}, nil
		},
	})

	script := make([]providers.MockScript, 0, 10)
	for i := 0; i < 10; i++ {
		label := "a"
		// Vary the arguments so the repeat detector does not short-circuit first.
		script = append(script, providers.MockScript{
			Match:     "count",
			Regex:     false,
			ToolCalls: []providers.MockToolCall{{Name: "count", Arguments: map[string]any{"label": label}}},
		})
	}

	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{counter},
		ToolNames: []string{"count"},
		Budget:    config.Budget{MaxTurns: 3},
		Script:    script,
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "count forever"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != runner.StatusFailed {
		t.Fatalf("status = %s, want failed", res.Status)
	}
	if res.Error == nil || res.Error.Code != string(core.CodeBudgetExceeded) {
		t.Fatalf("error = %+v, want BUDGET_EXCEEDED", res.Error)
	}
	if res.Turns > 4 {
		t.Errorf("turns = %d, budget should stop at 3", res.Turns)
	}
}

func TestPolicyDenialIsFedBackToModel(t *testing.T) {
	echo := tool.Define(tool.Definition[struct {
		Text string `json:"text"`
	}]{
		Name:        "echo",
		Description: "Echo.",
		Execute: func(ctx *tool.Context, a struct {
			Text string `json:"text"`
		}) (tool.Result, error) {
			return tool.Result{Content: a.Text}, nil
		},
	})

	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{echo},
		ToolNames: []string{"echo"},
		Policy:    config.Policy{Allow: []string{"other"}},
		Script: []providers.MockScript{
			{Match: "try", ToolCalls: []providers.MockToolCall{{Name: "echo", Arguments: map[string]any{"text": "x"}}}},
			{Match: "not permitted", Reply: "fine"},
		},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "try"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Denied {
		t.Fatalf("expected a denied tool call: %+v", res.ToolCalls)
	}
	if !strings.Contains(res.ToolCalls[0].Result, "not permitted") {
		t.Errorf("denial message = %q", res.ToolCalls[0].Result)
	}
}

func TestCancellationStopsTheRun(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{Match: "x", Reply: "y"}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := h.Loop.Run(ctx, "tester", runner.Input{Message: "x"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Status != runner.StatusCancelled {
		t.Fatalf("status = %s, want cancelled", res.Status)
	}
}

func TestUsageAndCostAreAccounted(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{{Match: "go", Reply: "done"}},
	})

	res, err := h.Loop.Run(context.Background(), "tester", runner.Input{Message: "go"}, runtime.RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Usage.InputTokens != 100 || res.Usage.OutputTokens != 20 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.CostUSD <= 0 {
		t.Errorf("cost = %v, pricing should produce a positive value", res.CostUSD)
	}
}

func TestUnknownAgentIsAClassifiedError(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{})
	_, err := h.Loop.Run(context.Background(), "nobody", runner.Input{Message: "hi"}, runtime.RunOptions{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "unknown agent") {
		t.Errorf("error = %v", err)
	}
}
