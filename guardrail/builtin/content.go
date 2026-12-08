package builtin

import (
	"context"
	"regexp"
	"strings"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/guardrail"
)

// MaxLength blocks oversized input, which protects against context bombs that
// would otherwise blow up both latency and cost.
func MaxLength(maxChars int) guardrail.Guardrail {
	if maxChars <= 0 {
		maxChars = 20_000
	}
	return &maxLengthGuardrail{
		Base: guardrail.Base{
			IDValue:     "max-length",
			StageValue:  config.StageInput,
			ActionValue: config.ActionBlock,
		},
		maxChars: maxChars,
	}
}

type maxLengthGuardrail struct {
	guardrail.Base
	maxChars int
}

func (g *maxLengthGuardrail) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	length := len([]rune(subject.Text))
	if length <= g.maxChars {
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}
	return guardrail.Verdict{
		Decision: guardrail.DecisionBlock,
		Reason:   "input exceeds " + itoa(g.maxChars) + " characters (" + itoa(length) + ")",
		Details:  map[string]any{"length": length, "maxChars": g.maxChars},
	}, nil
}

// DenyTopics blocks messages mentioning configured topics.
type DenyTopicsOptions struct {
	Topics []string
	// Word uses word boundaries instead of substring matching.
	Word bool
}

// DenyTopics returns the topic denylist guardrail.
func DenyTopics(opts DenyTopicsOptions) guardrail.Guardrail {
	topics := make([]string, 0, len(opts.Topics))
	for _, t := range opts.Topics {
		if t = strings.TrimSpace(t); t != "" {
			topics = append(topics, t)
		}
	}
	return &denyTopicsGuardrail{
		Base: guardrail.Base{
			IDValue:     "deny-topics",
			StageValue:  config.StageInput,
			ActionValue: config.ActionBlock,
		},
		topics: topics,
		word:   opts.Word,
	}
}

type denyTopicsGuardrail struct {
	guardrail.Base
	topics []string
	word   bool
}

func (g *denyTopicsGuardrail) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	haystack := strings.ToLower(subject.Text)
	for _, topic := range g.topics {
		needle := strings.ToLower(topic)
		hit := strings.Contains(haystack, needle)
		if g.word {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(needle) + `\b`)
			hit = re.MatchString(haystack)
		}
		if hit {
			return guardrail.Verdict{
				Decision: guardrail.DecisionBlock,
				Reason:   "denied topic: " + topic,
				Details:  map[string]any{"topic": topic},
			}, nil
		}
	}
	return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
}

// SecretLeak redacts key: value pairs that look like credentials.
func SecretLeak(keys []string) guardrail.Guardrail {
	if len(keys) == 0 {
		keys = []string{"apiKey", "password", "secret", "token"}
	}
	quoted := make([]string, 0, len(keys))
	for _, k := range keys {
		quoted = append(quoted, regexp.QuoteMeta(k))
	}
	pattern := regexp.MustCompile(`(?i)\b(` + strings.Join(quoted, "|") + `)\b\s*[:=]\s*["']?([A-Za-z0-9_\-]{12,})`)

	return &secretLeakGuardrail{
		Base: guardrail.Base{
			IDValue:     "secret-leak",
			StageValue:  config.StageOutput,
			ActionValue: config.ActionRedact,
		},
		pattern: pattern,
	}
}

type secretLeakGuardrail struct {
	guardrail.Base
	pattern *regexp.Regexp
}

func (g *secretLeakGuardrail) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	matches := g.pattern.FindAllStringSubmatch(subject.Text, -1)
	if len(matches) == 0 {
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}
	var found []string
	for _, m := range matches {
		found = append(found, m[1])
	}
	redacted := g.pattern.ReplaceAllString(subject.Text, "$1: [redacted]")
	return guardrail.Verdict{
		Decision: guardrail.DecisionRedact,
		Reason:   "possible secret leak (" + itoa(len(matches)) + " occurrence(s))",
		Payload:  redacted,
		Details:  map[string]any{"keys": found},
	}, nil
}
