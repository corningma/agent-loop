// Package runner implements the single-agent tool loop and its guard rails:
// budget enforcement, tool policy and repetition detection.
package runner

import (
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// BudgetState is the live consumption of one run.
type BudgetState struct {
	Turns        int     `json:"turns"`
	ToolCalls    int     `json:"toolCalls"`
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUsd"`
}

// Budget tracks and enforces the six run limits.
type Budget struct {
	limits  config.Budget
	state   BudgetState
	started time.Time
	warned  map[string]struct{}
	now     func() time.Time
}

// NewBudget builds a tracker. now may be nil (time.Now).
func NewBudget(limits config.Budget, now func() time.Time) *Budget {
	if now == nil {
		now = time.Now
	}
	return &Budget{limits: limits, started: now(), warned: map[string]struct{}{}, now: now}
}

// Limits returns the effective limits.
func (b *Budget) Limits() config.Budget { return b.limits }

// State returns a copy of the consumption so far.
func (b *Budget) State() BudgetState { return b.state }

// Elapsed reports wall-clock time spent.
func (b *Budget) Elapsed() time.Duration { return b.now().Sub(b.started) }

// AddTurn increments the turn counter.
func (b *Budget) AddTurn() { b.state.Turns++ }

// AddToolCall increments the tool-call counter.
func (b *Budget) AddToolCall() { b.state.ToolCalls++ }

// AddUsage accumulates token usage and cost.
func (b *Budget) AddUsage(usage model.Usage, costUSD float64) {
	b.state.InputTokens += usage.InputTokens
	b.state.OutputTokens += usage.OutputTokens
	b.state.CostUSD += costUSD
}

type dimension struct {
	name  string
	used  float64
	limit float64
}

func (b *Budget) dimensions() []dimension {
	return []dimension{
		{"turns", float64(b.state.Turns), float64(b.limits.MaxTurns)},
		{"toolCalls", float64(b.state.ToolCalls), float64(b.limits.MaxToolCalls)},
		{"inputTokens", float64(b.state.InputTokens), float64(b.limits.MaxInputTokens)},
		{"outputTokens", float64(b.state.OutputTokens), float64(b.limits.MaxOutputTokens)},
		{"costUsd", b.state.CostUSD, b.limits.MaxCostUSD},
		{"wallClockMs", float64(b.Elapsed().Milliseconds()), float64(b.limits.MaxWallClock.Milliseconds())},
	}
}

// Exceeded returns the first exceeded dimension, if any.
func (b *Budget) Exceeded() (string, bool) {
	for _, d := range b.dimensions() {
		if d.limit > 0 && d.used >= d.limit {
			return d.name, true
		}
	}
	return "", false
}

// ThrowIfExceeded returns a BUDGET_EXCEEDED error when a limit is hit.
func (b *Budget) ThrowIfExceeded() error {
	name, exceeded := b.Exceeded()
	if !exceeded {
		return nil
	}
	for _, d := range b.dimensions() {
		if d.name == name {
			return core.NewError(core.CodeBudgetExceeded,
				"budget exceeded: %s %.4g >= %.4g", d.name, d.used, d.limit).
				WithDetails(map[string]any{
					"dimension": name,
					"used":      d.used,
					"limit":     d.limit,
				})
		}
	}
	return core.NewError(core.CodeBudgetExceeded, "budget exceeded")
}

// NewlyNearLimit returns dimensions that just crossed the warning ratio.
func (b *Budget) NewlyNearLimit() []string {
	ratio := 0.8
	if b.limits.WarnAtRatio != nil {
		ratio = *b.limits.WarnAtRatio
	}
	var out []string
	for _, d := range b.dimensions() {
		if d.limit <= 0 {
			continue
		}
		r := d.used / d.limit
		if r < ratio || r >= 1 {
			continue
		}
		if _, already := b.warned[d.name]; already {
			continue
		}
		b.warned[d.name] = struct{}{}
		out = append(out, d.name)
	}
	return out
}
