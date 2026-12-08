package guardrail

import (
	"context"
	"sort"
	"sync"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
)

// EventSink receives guardrail trigger events. core.EventBus satisfies it.
type EventSink interface {
	Emit(eventType core.EventType, turn int, data map[string]any) core.Event
}

// Pipeline runs guardrails per stage in registration order.
//
// Semantics:
//   - allow  -> continue unchanged
//   - redact -> replace the text and continue with the redacted version
//   - block  -> return GUARDRAIL_BLOCKED
//
// A guardrail that panics or errors is treated as a block (fail closed): a broken
// policy check must not silently let traffic through.
type Pipeline struct {
	mu     sync.RWMutex
	stages map[config.GuardrailStage][]Guardrail
	events EventSink
}

// NewPipeline builds a pipeline from guardrails.
func NewPipeline(guardrails []Guardrail, events EventSink) *Pipeline {
	p := &Pipeline{stages: map[config.GuardrailStage][]Guardrail{}, events: events}
	for _, g := range guardrails {
		p.Add(g)
	}
	return p
}

// AttachEvents routes triggered events to a bus (per-run wiring).
func (p *Pipeline) AttachEvents(events EventSink) *Pipeline {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = events
	return p
}

// Add appends a guardrail.
func (p *Pipeline) Add(g Guardrail) *Pipeline {
	p.mu.Lock()
	defer p.mu.Unlock()
	stage := g.Stage()
	p.stages[stage] = append(p.stages[stage], g)
	return p
}

// Guardrails returns the guardrails for a stage (or all when stage is empty).
func (p *Pipeline) Guardrails(stage config.GuardrailStage) []Guardrail {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if stage != "" {
		return append([]Guardrail{}, p.stages[stage]...)
	}
	var all []Guardrail
	for _, list := range p.stages {
		all = append(all, list...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ID() < all[j].ID() })
	return all
}

// Len reports how many guardrails are configured.
func (p *Pipeline) Len() int { return len(p.Guardrails("")) }

// Result is the outcome of one pipeline pass.
type Result struct {
	Text     string
	Outcomes []Outcome
}

// Run executes every guardrail registered for the subject's stage.
func (p *Pipeline) Run(ctx context.Context, subject Subject) (Result, error) {
	chain := p.Guardrails(subject.Stage)
	text := subject.Text
	outcomes := make([]Outcome, 0, len(chain))

	for _, g := range chain {
		current := subject
		current.Text = text

		verdict, err := safeCheck(ctx, g, current)
		if err != nil {
			verdict = Verdict{
				Decision: DecisionBlock,
				Reason:   "guardrail \"" + g.ID() + "\" failed: " + err.Error(),
			}
		}

		outcome := Outcome{
			ID:       g.ID(),
			Stage:    g.Stage(),
			Action:   g.Action(),
			Decision: verdict.Decision,
			Reason:   verdict.Reason,
			Details:  verdict.Details,
		}

		switch verdict.Decision {
		case DecisionBlock:
			outcomes = append(outcomes, outcome)
			p.emit(g, "block", verdict)
			return Result{Text: text, Outcomes: outcomes}, core.NewError(core.CodeGuardrailBlocked,
				"blocked by guardrail %q: %s", g.ID(), defaultReason(verdict.Reason)).
				WithDetails(mergeDetails(map[string]any{
					"guardrail": g.ID(),
					"stage":     string(g.Stage()),
					"reason":    verdict.Reason,
				}, verdict.Details))

		case DecisionRedact:
			if verdict.Payload == "" {
				// A redact verdict without a payload is a warning: never silently
				// drop content the caller expects to be present.
				outcome.Decision = DecisionAllow
				outcomes = append(outcomes, outcome)
				p.emit(g, "warn", Verdict{Reason: verdict.Reason + " (redact without payload)"})
				continue
			}
			text = verdict.Payload
			outcomes = append(outcomes, outcome)
			p.emit(g, "redact", verdict)

		default:
			outcomes = append(outcomes, outcome)
			if verdict.Reason != "" {
				p.emit(g, string(g.Action()), verdict)
			}
		}
	}
	return Result{Text: text, Outcomes: outcomes}, nil
}

func safeCheck(ctx context.Context, g Guardrail, subject Subject) (verdict Verdict, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = core.NewError(core.CodeInternal, "guardrail %q panicked: %v", g.ID(), r)
		}
	}()
	return g.Check(ctx, subject)
}

func (p *Pipeline) emit(g Guardrail, action string, v Verdict) {
	p.mu.RLock()
	sink := p.events
	p.mu.RUnlock()
	if sink == nil {
		return
	}
	sink.Emit(core.EventGuardrail, -1, map[string]any{
		"id":      g.ID(),
		"stage":   string(g.Stage()),
		"action":  action,
		"reason":  v.Reason,
		"details": v.Details,
	})
}

func defaultReason(r string) string {
	if r == "" {
		return "policy violation"
	}
	return r
}

func mergeDetails(base, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}
