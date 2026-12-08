// Package builtin holds the guardrails that ship with the framework.
package builtin

import (
	"context"
	"regexp"
	"strings"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/guardrail"
)

type piiDetector struct {
	name    string
	pattern *regexp.Regexp
	mask    func(string, int) string
}

// PIIOptions selects detectors and masking behaviour.
type PIIOptions struct {
	// Kinds limits the enabled detectors. Empty enables the four lowest
	// false-positive detectors (email, phone-cn, id-card-cn, api-key).
	Kinds []string
	// Mask disables redaction when explicitly set to false (detect-only mode).
	// Nil means "redact", which is what almost every caller wants; a plain bool
	// would make the zero value silently dangerous.
	Mask *bool
	// KeepTail keeps trailing characters visible for human verification.
	KeepTail int
}

var piiDetectors = map[string]piiDetector{
	"email": {
		name:    "email",
		pattern: regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.-]{2,}`),
		mask:    func(m string, _ int) string { return "***@***" },
	},
	"phone-cn": {
		name:    "phone-cn",
		pattern: regexp.MustCompile(`(?:^|\D)(1[3-9]\d{9})(?:\D|$)`),
		mask: func(m string, keep int) string {
			digits := digitsOnly(m)
			return maskTail(digits, keep, "***")
		},
	},
	"id-card-cn": {
		name:    "id-card-cn",
		pattern: regexp.MustCompile(`(?:^|\D)(\d{17}[\dXx])(?:\D|$)`),
		mask: func(m string, keep int) string {
			return maskTail(digitsOrX(m), keep, "***")
		},
	},
	"bank-card": {
		name:    "bank-card",
		pattern: regexp.MustCompile(`(?:^|\D)(\d{16,19})(?:\D|$)`),
		mask: func(m string, keep int) string {
			d := digitsOnly(m)
			if keep > 4 {
				keep = 4
			}
			if len(d) <= keep {
				return d
			}
			return "**** **** **** " + d[len(d)-keep:]
		},
	},
	"credit-card": {
		name:    "credit-card",
		pattern: regexp.MustCompile(`(?:^|\D)((?:\d[ -]?){13,19})(?:\D|$)`),
		mask: func(m string, keep int) string {
			return maskTail(digitsOnly(m), keep, "***")
		},
	},
	"ipv4": {
		name:    "ipv4",
		pattern: regexp.MustCompile(`(?:^|\D)((?:\d{1,3}\.){3}\d{1,3})(?:\D|$)`),
		mask:    func(string, int) string { return "***.***.***.***" },
	},
	"api-key": {
		name:    "api-key",
		pattern: regexp.MustCompile(`\b(?:sk|pk|ghp|gho|xox[baprs])[-_][A-Za-z0-9_-]{16,}\b`),
		mask: func(m string, keep int) string {
			if len(m) <= 4+keep {
				return "***"
			}
			return m[:4] + "***" + m[len(m)-keep:]
		},
	},
}

// PII returns a regex-based PII detector.
//
// The patterns are deliberately conservative: over-redacting order ids or
// timestamps is a common production complaint.
func PII(opts PIIOptions) guardrail.Guardrail {
	kinds := opts.Kinds
	if len(kinds) == 0 {
		kinds = []string{"email", "phone-cn", "id-card-cn", "api-key"}
	}
	keep := opts.KeepTail
	if keep <= 0 {
		keep = 2
	}

	detectors := make([]piiDetector, 0, len(kinds))
	for _, k := range kinds {
		if d, ok := piiDetectors[k]; ok {
			detectors = append(detectors, d)
		}
	}

	mask := true
	if opts.Mask != nil {
		mask = *opts.Mask
	}
	return &piiGuardrail{
		Base: guardrail.Base{
			IDValue:     "pii",
			StageValue:  config.StageInput,
			ActionValue: config.ActionRedact,
		},
		detectors: detectors,
		mask:      mask,
		keep:      keep,
	}
}

type piiGuardrail struct {
	guardrail.Base
	detectors []piiDetector
	mask      bool
	keep      int
}

func (g *piiGuardrail) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	var found []string
	counts := map[string]int{}
	out := subject.Text

	for _, d := range g.detectors {
		// Detectors use a capturing group so the surrounding characters matched
		// by the boundary guards are preserved rather than swallowed.
		replaced := d.pattern.ReplaceAllStringFunc(out, func(match string) string {
			counts[d.name]++
			if !g.mask {
				return match
			}
			sub := d.pattern.FindStringSubmatch(match)
			if len(sub) > 1 {
				masked := d.mask(sub[1], g.keep)
				return strings.Replace(match, sub[1], masked, 1)
			}
			return d.mask(match, g.keep)
		})
		out = replaced
	}
	for name, n := range counts {
		found = append(found, name+"x"+itoa(n))
	}
	if len(counts) == 0 {
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}

	verdict := guardrail.Verdict{
		Decision: guardrail.DecisionAllow,
		Reason:   "PII detected: " + strings.Join(found, ", "),
		Details:  map[string]any{"kinds": counts},
	}
	if g.mask {
		verdict.Decision = guardrail.DecisionRedact
		verdict.Payload = out
	}
	return verdict, nil
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func digitsOrX(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == 'X' || r == 'x' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func maskTail(s string, keep int, prefix string) string {
	if keep <= 0 || len(s) <= keep {
		return prefix
	}
	return prefix + s[len(s)-keep:]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	pos := len(b)
	for n > 0 {
		pos--
		b[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(b[pos:])
}
