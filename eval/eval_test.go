package eval_test

import (
	"context"
	"testing"

	"github.com/corningma/agent-loop/eval"
	"github.com/corningma/agent-loop/internaltest"
	"github.com/corningma/agent-loop/model/providers"
)

func TestReportGradesPassingAndFailingCases(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{
			{Match: "hello", Reply: "hi there"},
			{Match: "hello", Reply: "hi there"},
		},
	})

	report, err := eval.Run(context.Background(), h.Loop, "smoke", []eval.Case{
		{Name: "says hi", Agent: "tester", Message: "hello", Expect: []eval.Assertion{eval.OutputContains("hi there")}},
		{Name: "wrong expectation", Agent: "tester", Message: "hello", Expect: []eval.Assertion{eval.OutputContains("nope")}},
	}, eval.Options{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if report.Total != 2 || report.Passed != 1 || report.Failed != 1 {
		t.Fatalf("report = %+v", report)
	}
	if report.Score != 0.5 {
		t.Errorf("score = %v", report.Score)
	}
	if len(report.Cases[1].Failures) == 0 {
		t.Error("expected a failure message")
	}
}

func TestAssertionsCoverToolsAndStructuredOutput(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Script: []providers.MockScript{
			{Match: "work", ToolCalls: []providers.MockToolCall{{
				Name:      "state_set",
				Arguments: map[string]any{"key": "k", "value": "v"},
			}}},
			{Match: `stored "k"`, ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "done",
					"result":  map[string]any{"ok": true, "score": 7},
				},
			}}},
		},
	})

	report, err := eval.Run(context.Background(), h.Loop, "structured", []eval.Case{{
		Name:    "finishes with structure",
		Agent:   "tester",
		Message: "work",
		Expect: []eval.Assertion{
			eval.ToolCalled("state_set"),
			eval.StructuredHas("result.ok", true),
			eval.StructuredHas("result.score", 7),
			eval.UnderTurns(3),
		},
	}}, eval.Options{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !report.Cases[0].Passed {
		t.Fatalf("failures = %v", report.Cases[0].Failures)
	}
}

func TestDigHandlesNestedPathsAndTypedPayloads(t *testing.T) {
	value := map[string]any{
		"result": map[string]any{
			"items": []any{
				map[string]any{"id": "A"},
				map[string]any{"id": "B"},
			},
		},
	}
	got, ok := eval.Dig(value, "result.items.1.id")
	if !ok || got != "B" {
		t.Fatalf("dig = %v %v", got, ok)
	}
	if _, ok := eval.Dig(value, "result.missing"); ok {
		t.Error("missing path should report false")
	}
}
