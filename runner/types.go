package runner

import (
	"context"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/memory"
	"github.com/corningma/agent-loop/model"
	"github.com/corningma/agent-loop/tool"
)

// Input starts a run.
type Input struct {
	// Message is the user/task message.
	Message string
	// Inputs are structured values available to tools via Context.Inputs.
	Inputs map[string]any
	// AdditionalInstructions is appended to the system prompt for this run only.
	AdditionalInstructions string
	// MaxTurns overrides the configured turn budget.
	MaxTurns int
	// Meta is recorded in results and snapshots for attribution.
	Meta map[string]any
}

// ApprovalRequest asks a human to sign off.
type ApprovalRequest struct {
	RunID    string
	ToolName string
	Args     map[string]any
	Reason   string
	Turn     int
}

// ApprovalFunc resolves an approval request.
type ApprovalFunc func(ctx context.Context, req ApprovalRequest) (bool, error)

// ToolCallRecord documents one executed tool call.
type ToolCallRecord struct {
	Turn       int            `json:"turn"`
	CallID     string         `json:"callId"`
	Name       string         `json:"name"`
	Args       map[string]any `json:"args"`
	Result     string         `json:"result"`
	IsError    bool           `json:"isError"`
	Denied     bool           `json:"denied,omitempty"`
	DurationMs int64          `json:"durationMs"`
	Data       any            `json:"-"`
}

// Result is the outcome of one run.
type Result struct {
	RunID      string           `json:"runId"`
	AgentID    string           `json:"agentId"`
	Status     string           `json:"status"`
	Output     string           `json:"output"`
	Structured any              `json:"structured,omitempty"`
	Turns      int              `json:"turns"`
	Usage      model.Usage      `json:"usage"`
	CostUSD    float64          `json:"costUsd"`
	DurationMs int64            `json:"durationMs"`
	ToolCalls  []ToolCallRecord `json:"toolCalls"`
	Messages   []model.Message  `json:"messages"`
	Error      *ResultError     `json:"error,omitempty"`
	Meta       map[string]any   `json:"meta,omitempty"`
}

// ResultError is the serialised failure.
type ResultError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Run statuses.
const (
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Options configures a Runner.
type Options struct {
	AgentID      string
	Model        string
	SystemPrompt string
	Tools        *tool.Registry
	// ToolNames limits the tools exposed to the model. Empty means "every tool
	// the policy allows".
	ToolNames []string
	Policy    config.Policy
	Budget    config.Budget
	Retry     core.RetryPolicy
	// Guardrails inspects input, tool arguments, tool output and the answer.
	Guardrails GuardrailRunner
	Logger     core.Logger
	Events     *core.EventBus
	Config     map[string]any
	Approvals  ApprovalFunc
	Store      memory.RunStore
	// MaxToolOutputChars caps one tool result appended to history.
	MaxToolOutputChars int
	// RepeatToolLimit is how many identical calls are tolerated.
	RepeatToolLimit int
	// Temperature and MaxOutputTokens override the model definition.
	Temperature     *float64
	MaxOutputTokens *int
	// Compact configures history compaction.
	Compact memory.CompactOptions
}

// GuardrailRunner is the subset of guardrail.Pipeline the runner needs. Defined
// here so the runner package does not import guardrail (keeps the dependency
// direction one-way).
type GuardrailRunner interface {
	Run(ctx context.Context, subject GuardrailSubject) (GuardrailResult, error)
}

// GuardrailSubject mirrors guardrail.Subject without importing it.
type GuardrailSubject struct {
	Stage    config.GuardrailStage
	Text     string
	ToolName string
	Meta     map[string]any
}

// GuardrailResult mirrors guardrail.Result.
type GuardrailResult struct {
	Text string
}
