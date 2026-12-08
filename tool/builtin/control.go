package builtin

import (
	"fmt"

	"github.com/corningma/agent-loop/tool"
)

// FinishArgs is the argument struct for finish.
type FinishArgs struct {
	Summary    string         `json:"summary" desc:"One-paragraph summary of what was accomplished"`
	Result     map[string]any `json:"result" desc:"Structured result payload for the caller"`
	Confidence *float64       `json:"confidence,omitempty" desc:"Self-reported confidence 0..1" min:"0" max:"1"`
}

// FinishPayload is what the finish tool returns as structured data.
type FinishPayload struct {
	Summary    string         `json:"summary"`
	Result     map[string]any `json:"result"`
	Confidence *float64       `json:"confidence,omitempty"`
}

// Finish returns the explicit termination tool.
//
// Without it the loop stops when the model returns no tool calls; with it the
// model can signal completion *and* hand back a structured payload in one step,
// which is what business integrations actually need.
func Finish() *tool.Registered {
	return tool.Define(tool.Definition[FinishArgs]{
		Name: "finish",
		Description: "Signal that the task is complete. Call this once you have everything needed. " +
			"The `result` payload is returned to the caller as structured output.",
		SideEffect: tool.SideEffectNone,
		Tags:       []string{"control"},
		Execute: func(ctx *tool.Context, args FinishArgs) (tool.Result, error) {
			payload := FinishPayload{Summary: args.Summary, Result: args.Result, Confidence: args.Confidence}
			return tool.Result{
				Content: fmt.Sprintf("Task marked complete: %s", args.Summary),
				Data:    payload,
				StopRun: true,
			}, nil
		},
	})
}

// AskHumanArgs is the argument struct for ask_human.
type AskHumanArgs struct {
	Question string   `json:"question" desc:"The question to ask" minlen:"1"`
	Options  []string `json:"options,omitempty" desc:"Optional suggested answers"`
}

// AskHuman returns the human-in-the-loop question tool.
func AskHuman() *tool.Registered {
	return tool.Define(tool.Definition[AskHumanArgs]{
		Name: "ask_human",
		Description: "Ask a human operator a question when information is missing or a decision is required. " +
			"Blocks until an answer arrives.",
		Timeout:    int64(600_000_000_000), // 10m
		SideEffect: tool.SideEffectNone,
		Tags:       []string{"control", "human"},
		Execute: func(ctx *tool.Context, args AskHumanArgs) (tool.Result, error) {
			if ctx.RequestApproval == nil {
				return tool.Result{
					Content: "No human is available in this run. Proceed with your best judgement.",
					IsError: true,
				}, nil
			}
			approved, err := ctx.RequestApproval(tool.ApprovalRequest{
				ToolName: "ask_human",
				Args:     map[string]any{"question": args.Question, "options": args.Options},
				Reason:   args.Question,
			})
			if err != nil {
				return tool.Result{}, err
			}
			if approved {
				return tool.Result{Content: "Human answered: approved / yes"}, nil
			}
			return tool.Result{Content: "Human answered: no"}, nil
		},
	})
}

// ControlTools returns finish + ask_human.
func ControlTools() []*tool.Registered {
	return []*tool.Registered{Finish(), AskHuman()}
}
