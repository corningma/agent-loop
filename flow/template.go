package flow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/enterprise/agentloop/core"
)

var templatePattern = regexp.MustCompile(`\$\{([a-zA-Z0-9_.]+)\}`)

// TemplateScope is what a template may reference.
type TemplateScope struct {
	Input   map[string]any
	Outputs map[string]any
	State   map[string]any
	Extra   map[string]any
}

// RenderTemplate substitutes ${input.x}, ${outputs.node.path}, ${state.k} and
// any Extra key.
//
// Unknown references are reported, not silently rendered as "": prompt drift is
// otherwise invisible until behaviour changes.
func RenderTemplate(tmpl string, scope TemplateScope) (string, []string) {
	var missing []string
	out := templatePattern.ReplaceAllStringFunc(tmpl, func(match string) string {
		groups := templatePattern.FindStringSubmatch(match)
		value, ok := lookup(groups[1], scope)
		if !ok {
			missing = append(missing, groups[1])
			return ""
		}
		if s, isString := value.(string); isString {
			return s
		}
		if b, err := json.MarshalIndent(value, "", "  "); err == nil {
			return string(b)
		}
		return fmt.Sprint(value)
	})
	return out, missing
}

// RenderValue walks maps/slices/strings and templates every string leaf.
func RenderValue(value any, scope TemplateScope) (any, []string) {
	switch v := value.(type) {
	case string:
		return RenderTemplate(v, scope)
	case map[string]any:
		out := make(map[string]any, len(v))
		var missing []string
		for k, item := range v {
			rendered, m := RenderValue(item, scope)
			out[k] = rendered
			missing = append(missing, m...)
		}
		return out, missing
	case []any:
		out := make([]any, len(v))
		var missing []string
		for i, item := range v {
			rendered, m := RenderValue(item, scope)
			out[i] = rendered
			missing = append(missing, m...)
		}
		return out, missing
	default:
		return value, nil
	}
}

// AssertNoMissing turns unresolved references into a node failure.
func AssertNoMissing(missing []string, where string) error {
	if len(missing) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	unique := make([]string, 0, len(missing))
	for _, m := range missing {
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		unique = append(unique, m)
	}
	return core.NewError(core.CodeFlowNodeFailed,
		"%s: unresolved template reference(s): %s", where, strings.Join(unique, ", ")).
		WithDetails(map[string]any{"missing": unique})
}

func lookup(path string, scope TemplateScope) (any, bool) {
	parts := strings.Split(path, ".")
	if len(parts) == 0 {
		return nil, false
	}

	var current any
	var ok bool
	switch parts[0] {
	case "input":
		current, ok = scope.Input, true
	case "outputs":
		current, ok = scope.Outputs, true
	case "state":
		current, ok = scope.State, true
	default:
		if scope.Extra == nil {
			return nil, false
		}
		current, ok = scope.Extra[parts[0]]
	}
	if !ok {
		return nil, false
	}
	if len(parts) == 1 {
		return current, true
	}

	for _, key := range parts[1:] {
		switch node := current.(type) {
		case map[string]any:
			current, ok = node[key]
			if !ok {
				return nil, false
			}
		case []any:
			// Numeric path segments index into slices.
			idx := -1
			if _, err := fmt.Sscanf(key, "%d", &idx); err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			current = node[idx]
		default:
			return nil, false
		}
	}
	return current, true
}
