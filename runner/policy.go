package runner

import (
	"encoding/json"
	"sort"

	"github.com/corningma/agent-loop/config"
)

// PolicyDecision is the outcome of evaluating policy for one tool.
type PolicyDecision struct {
	Allowed       bool
	Reason        string
	NeedsApproval bool
}

// EvaluatePolicy applies the deny/allow/approval rules.
//
// Order matters: deny always wins, a non-empty allow is a strict allowlist, and
// approval is orthogonal to permission.
func EvaluatePolicy(policy config.Policy, toolName string) PolicyDecision {
	for _, d := range policy.Deny {
		if d == "*" || d == toolName {
			return PolicyDecision{Allowed: false, Reason: "tool \"" + toolName + "\" is explicitly denied by policy"}
		}
	}
	if len(policy.Allow) > 0 {
		granted := false
		for _, a := range policy.Allow {
			if a == "*" || a == toolName {
				granted = true
				break
			}
		}
		if !granted {
			return PolicyDecision{Allowed: false, Reason: "tool \"" + toolName + "\" is not in the allowlist"}
		}
	}
	for _, r := range policy.RequireApproval {
		if r == "*" || r == toolName {
			return PolicyDecision{Allowed: false, Reason: "tool \"" + toolName + "\" requires human approval", NeedsApproval: true}
		}
	}
	return PolicyDecision{Allowed: true}
}

// VisibleToolNames returns the tool names the model may see.
func VisibleToolNames(policy config.Policy, registered []string) []string {
	out := make([]string, 0, len(registered))
	for _, name := range registered {
		denied := false
		for _, d := range policy.Deny {
			if d == "*" || d == name {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		if len(policy.Allow) == 0 {
			out = append(out, name)
			continue
		}
		for _, a := range policy.Allow {
			if a == "*" || a == name {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// RepeatDetector catches a model calling the same tool with identical arguments
// over and over, which is the most common way a run burns its budget.
type RepeatDetector struct {
	limit  int
	counts map[string]int
}

// NewRepeatDetector builds a detector. limit <= 0 uses 3.
func NewRepeatDetector(limit int) *RepeatDetector {
	if limit <= 0 {
		limit = 3
	}
	return &RepeatDetector{limit: limit, counts: map[string]int{}}
}

// Observe records a call and reports whether it exceeded the limit.
func (d *RepeatDetector) Observe(toolName string, args map[string]any) bool {
	key := toolName + ":" + canonicalArgs(args)
	d.counts[key]++
	return d.counts[key] > d.limit
}

// Reset clears the counters.
func (d *RepeatDetector) Reset() { d.counts = map[string]int{} }

func canonicalArgs(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(b)
}
