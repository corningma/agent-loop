// Package guardrail implements the four-stage content inspection pipeline.
package guardrail

import (
	"context"

	"github.com/corningma/agent-loop/config"
)

// Decision is the verdict a guardrail returns.
type Decision string

const (
	DecisionAllow  Decision = "allow"
	DecisionBlock  Decision = "block"
	DecisionRedact Decision = "redact"
)

// Subject is the payload under inspection.
type Subject struct {
	Stage config.GuardrailStage
	// Text is what is inspected (user input, tool args JSON, tool output or the
	// final answer).
	Text     string
	ToolName string
	Meta     map[string]any
}

// Verdict is a guardrail's answer.
type Verdict struct {
	Decision Decision
	Reason   string
	// Payload replaces Text when Decision is redact.
	Payload string
	Details map[string]any
}

// Guardrail is one check. Implementations must be safe for concurrent use.
type Guardrail interface {
	ID() string
	Stage() config.GuardrailStage
	Action() config.GuardrailAction
	Check(ctx context.Context, subject Subject) (Verdict, error)
}

// Outcome records what happened for one guardrail in one pass.
type Outcome struct {
	ID       string                 `json:"id"`
	Stage    config.GuardrailStage  `json:"stage"`
	Action   config.GuardrailAction `json:"action"`
	Decision Decision               `json:"decision"`
	Reason   string                 `json:"reason,omitempty"`
	Details  map[string]any         `json:"details,omitempty"`
}

// Base supplies the identity methods so implementations only write Check.
type Base struct {
	IDValue     string
	StageValue  config.GuardrailStage
	ActionValue config.GuardrailAction
}

func (b Base) ID() string                     { return b.IDValue }
func (b Base) Stage() config.GuardrailStage   { return b.StageValue }
func (b Base) Action() config.GuardrailAction { return b.ActionValue }
