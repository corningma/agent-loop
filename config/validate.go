package config

import (
	"fmt"
	"strings"

	"github.com/corningma/agent-loop/core"
)

// Validate performs cross-field checks that struct decoding cannot express.
// Every problem is collected so one validate run reports everything at once.
func Validate(c *Config) error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if c.Version != Version {
		add("version must be %d, got %d", Version, c.Version)
	}
	if len(c.Models) == 0 {
		add("no models defined")
	}

	// `flows:` used to be silently ignored — it looked like it registered flows
	// but nothing consumed it. Fail loudly instead of silently doing nothing.
	if len(c.Flows) > 0 {
		add("`flows` is not supported: declare flows under `pipelines:` " +
			"(declarative) or pass them to runtime.BuildOptions.Flows (programmatic)")
	}
	for i := range c.Pipelines {
		if err := ValidatePipeline(&c.Pipelines[i]); err != nil {
			// ValidatePipeline already aggregates its own problems; fold them in
			// so one validate run reports everything at once.
			add("%s", err.Error())
		}
	}

	modelIDs := map[string]struct{}{}
	for _, m := range c.Models {
		if m.ID == "" {
			add("a model is missing id")
			continue
		}
		if _, dup := modelIDs[m.ID]; dup {
			add("duplicate model id %q", m.ID)
		}
		modelIDs[m.ID] = struct{}{}
	}

	for _, m := range c.Models {
		if m.Provider == "" {
			add("model %q is missing provider", m.ID)
		} else if _, ok := c.Providers[m.Provider]; !ok {
			add("model %q references unknown provider %q (known: %s)", m.ID, m.Provider, strings.Join(sortedKeys(c.Providers), ", "))
		}
		if m.Model == "" {
			add("model %q is missing the upstream model name", m.ID)
		}
		if m.Temperature < 0 || m.Temperature > 2 {
			add("model %q temperature must be within [0,2]", m.ID)
		}
		if m.ContextWindow < 0 {
			add("model %q contextWindow must be positive", m.ID)
		}
		if m.Pricing != nil && (m.Pricing.InputPerMTok < 0 || m.Pricing.OutputPerMTok < 0) {
			add("model %q pricing must be non-negative", m.ID)
		}
	}

	for _, m := range c.Models {
		for _, f := range m.Fallback {
			if _, ok := modelIDs[f]; !ok {
				add("model %q fallback %q is not defined", m.ID, f)
			}
		}
	}
	if len(c.Models) > 0 {
		if _, ok := modelIDs[c.Defaults.Model]; !ok {
			add("defaults.model %q is not defined", c.Defaults.Model)
		}
	}

	agentIDs := map[string]struct{}{}
	for _, a := range c.Agents {
		if a.ID == "" {
			add("an agent is missing id")
			continue
		}
		if _, dup := agentIDs[a.ID]; dup {
			add("duplicate agent id %q", a.ID)
		}
		agentIDs[a.ID] = struct{}{}
		if a.Model == "" {
			add("agent %q is missing model", a.ID)
		} else if _, ok := modelIDs[a.Model]; !ok {
			add("agent %q references unknown model %q", a.ID, a.Model)
		}
		for _, g := range a.Guardrails {
			if _, ok := c.GuardrailByID(g); !ok {
				add("agent %q references unknown guardrail %q", a.ID, g)
			}
		}
		if a.Temperature != nil && (*a.Temperature < 0 || *a.Temperature > 2) {
			add("agent %q temperature must be within [0,2]", a.ID)
		}
	}

	guardrailIDs := map[string]struct{}{}
	for _, g := range c.Guardrails {
		if g.ID == "" {
			add("a guardrail is missing id")
			continue
		}
		if _, dup := guardrailIDs[g.ID]; dup {
			add("duplicate guardrail id %q", g.ID)
		}
		guardrailIDs[g.ID] = struct{}{}
		if g.Kind == "" {
			add("guardrail %q is missing kind", g.ID)
		}
		switch g.Stage {
		case StageInput, StagePreTool, StagePostTool, StageOutput:
		default:
			add("guardrail %q has invalid stage %q", g.ID, g.Stage)
		}
		switch g.Action {
		case ActionBlock, ActionRedact, ActionWarn:
		default:
			add("guardrail %q has invalid action %q", g.ID, g.Action)
		}
		// A blocking postTool guardrail would leave an assistant tool_calls
		// message without matching tool results, which every provider rejects.
		if g.Stage == StagePostTool && g.Action == ActionBlock {
			add("guardrail %q: postTool stage cannot use action=block (use redact)", g.ID)
		}
	}

	if c.Memory.CompactAfterTokens <= 0 {
		add("memory.compactAfterTokens must be positive")
	}
	if c.Memory.KeepLastTurns <= 0 {
		add("memory.keepLastTurns must be positive")
	}
	switch c.Memory.Strategy {
	case StrategySlidingWindow, StrategySummary, StrategyTokenBudget, "":
	default:
		add("memory.strategy %q is invalid", c.Memory.Strategy)
	}
	if c.Server.Port < 0 || c.Server.Port > 65535 {
		add("server.port out of range")
	}

	if len(problems) > 0 {
		return core.NewError(core.CodeConfigInvalid,
			"invalid configuration:\n  - %s", strings.Join(problems, "\n  - ")).
			WithDetails(map[string]any{"problems": problems})
	}
	return nil
}
