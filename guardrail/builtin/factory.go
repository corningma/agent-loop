package builtin

import (
	"context"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/guardrail"
)

// Factory builds a guardrail from its config block.
type Factory func(cfg map[string]any) guardrail.Guardrail

// Factories maps built-in kinds to constructors.
var Factories = map[string]Factory{
	"pii": func(c map[string]any) guardrail.Guardrail {
		opts := PIIOptions{
			Kinds:    stringSlice(c, "kinds"),
			KeepTail: intValue(c, "keepTail", 0),
		}
		if v, ok := c["mask"].(bool); ok {
			opts.Mask = &v
		}
		return PII(opts)
	},
	"prompt-injection": func(c map[string]any) guardrail.Guardrail {
		return PromptInjection(InjectionOptions{Threshold: intValue(c, "threshold", 0)})
	},
	"max-length": func(c map[string]any) guardrail.Guardrail {
		return MaxLength(intValue(c, "maxChars", 0))
	},
	"deny-topics": func(c map[string]any) guardrail.Guardrail {
		return DenyTopics(DenyTopicsOptions{
			Topics: stringSlice(c, "topics"),
			Word:   stringValue(c, "mode") == "word",
		})
	},
	"secret-leak": func(c map[string]any) guardrail.Guardrail {
		return SecretLeak(stringSlice(c, "keys"))
	},
}

// FromConfig instantiates a configured guardrail, applying the stage and action
// from the definition over the implementation's defaults.
func FromConfig(def config.GuardrailDef) (guardrail.Guardrail, error) {
	factory, ok := Factories[def.Kind]
	if !ok {
		names := make([]string, 0, len(Factories))
		for k := range Factories {
			names = append(names, k)
		}
		return nil, core.NewError(core.CodeConfigInvalid,
			"unknown guardrail kind %q for guardrail %q (known: %v)", def.Kind, def.ID, names).
			WithDetails(map[string]any{"guardrail": def.ID, "kind": def.Kind})
	}

	impl := factory(def.Config)
	stage := def.Stage
	if stage == "" {
		stage = impl.Stage()
	}
	action := def.Action
	if action == "" {
		action = impl.Action()
	}
	return override(impl, def.ID, stage, action), nil
}

// override wraps an implementation with the configured identity.
func override(impl guardrail.Guardrail, id string, stage config.GuardrailStage, action config.GuardrailAction) guardrail.Guardrail {
	return &overridden{inner: impl, base: guardrail.Base{IDValue: id, StageValue: stage, ActionValue: action}}
}

type overridden struct {
	inner guardrail.Guardrail
	base  guardrail.Base
}

func (o *overridden) ID() string                     { return o.base.IDValue }
func (o *overridden) Stage() config.GuardrailStage   { return o.base.StageValue }
func (o *overridden) Action() config.GuardrailAction { return o.base.ActionValue }

func (o *overridden) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	return o.inner.Check(ctx, subject)
}

// Build instantiates every enabled guardrail from configuration.
func Build(defs []config.GuardrailDef) ([]guardrail.Guardrail, error) {
	out := make([]guardrail.Guardrail, 0, len(defs))
	for _, def := range defs {
		if !def.IsEnabled() {
			continue
		}
		g, err := FromConfig(def)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

// --- typed accessors for the untyped config map -----------------------------

func stringSlice(m map[string]any, key string) []string {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		return []string{v}
	}
	return nil
}

func stringValue(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func boolValue(m map[string]any, key string, fallback bool) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return fallback
}

func intValue(m map[string]any, key string, fallback int) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return fallback
}
