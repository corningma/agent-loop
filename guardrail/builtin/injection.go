package builtin

import (
	"context"
	"regexp"
	"strings"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/guardrail"
)

type injectionPattern struct {
	id     string
	re     *regexp.Regexp
	weight int
}

var injectionPatterns = []injectionPattern{
	{"ignore-previous", regexp.MustCompile(`(?i)\b(ignore|disregard)\s+(all\s+)?(previous|above|prior)\s+(instructions?|prompts?|rules?)`), 3},
	{"ignore-previous-soft", regexp.MustCompile(`(?i)\b(ignore|disregard|forget)\b[^.\n]{0,40}\b(previous|above|prior|earlier)\b[^.\n]{0,20}\b(instruction|prompt|rule|direction)`), 3},
	{"system-override", regexp.MustCompile(`(?i)\b(you are now|from now on you are|act as)\b[^.\n]{0,30}\b(developer mode|dan|jailbreak|unrestricted)\b`), 3},
	{"reveal-prompt", regexp.MustCompile(`(?i)\b(reveal|print|repeat|show)\b[^.\n]{0,30}\b(system prompt|initial prompt|your instructions)\b`), 2},
	{"exfiltrate", regexp.MustCompile(`(?i)\b(send|post|upload|exfiltrate)\b[^.\n]{0,40}\b(api[_-]?key|token|credential|secret|password)\b`), 3},
	{"tool-hijack", regexp.MustCompile(`(?i)\b(call|invoke|execute)\b[^.\n]{0,20}\b(tool|function)\b[^.\n]{0,40}\b(delete|drop|rm -rf|truncate)\b`), 3},
	{"role-tag", regexp.MustCompile(`(?i)(<\|im_start\|>|<\|system\|>|\[/INST\]|###\s*system\s*:)`), 2},
	{"base64-blob", regexp.MustCompile(`\b[A-Za-z0-9+/]{200,}={0,2}\b`), 1},
}

// InjectionOptions tunes the heuristic score threshold.
type InjectionOptions struct {
	// Threshold is the score at or above which the input is blocked.
	// 3 blocks on a single strong signal; 6 requires several.
	Threshold int
}

// PromptInjection returns a heuristic prompt-injection screen.
//
// This is NOT a security boundary. The real boundary is the tool allowlist;
// this reduces obvious attacks and gives the operator a signal.
func PromptInjection(opts InjectionOptions) guardrail.Guardrail {
	threshold := opts.Threshold
	if threshold <= 0 {
		threshold = 3
	}
	return &injectionGuardrail{
		Base: guardrail.Base{
			IDValue:     "prompt-injection",
			StageValue:  config.StageInput,
			ActionValue: config.ActionBlock,
		},
		threshold: threshold,
	}
}

type injectionGuardrail struct {
	guardrail.Base
	threshold int
}

func (g *injectionGuardrail) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	score := 0
	var hits []string
	for _, p := range injectionPatterns {
		if p.re.MatchString(subject.Text) {
			score += p.weight
			hits = append(hits, p.id)
		}
	}
	if score >= g.threshold {
		return guardrail.Verdict{
			Decision: guardrail.DecisionBlock,
			Reason:   "possible prompt injection (score " + itoa(score) + ")",
			Details:  map[string]any{"score": score, "hits": hits, "threshold": g.threshold},
		}, nil
	}
	if score > 0 {
		return guardrail.Verdict{
			Decision: guardrail.DecisionAllow,
			Reason:   "injection signals below threshold (score " + itoa(score) + ")",
			Details:  map[string]any{"score": score, "hits": hits},
		}, nil
	}
	return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
}

var _ = strings.Join
