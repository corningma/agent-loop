package providers

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// MockScript is one rule for the deterministic test provider.
type MockScript struct {
	// Match is a substring (or regexp when Regex) of the last user/tool message.
	Match     string
	Regex     bool
	Reply     string
	ToolCalls []MockToolCall
	// Finish overrides the derived finish reason.
	Finish model.FinishReason
	// Error makes the call fail so retry/fallback paths can be exercised.
	Error *MockError
}

// MockToolCall describes a tool invocation the scripted model should emit.
type MockToolCall struct {
	Name      string
	Arguments map[string]any
}

// MockError describes a scripted failure.
type MockError struct {
	Code      core.Code
	Retryable bool
}

// Mock is a deterministic provider for tests and evals.
//
// Rules are consumed in order and each fires at most once, so scripts read like
// a conversation: first call does X, the call after its result does Y.
type Mock struct {
	id     string
	mu     sync.Mutex
	script []MockScript
	reply  string
	calls  []model.Request
	usage  model.Usage
	delay  time.Duration
}

// NewMock builds a mock provider.
func NewMock(id string, script []MockScript, fallbackReply string) *Mock {
	if fallbackReply == "" {
		fallbackReply = "ok"
	}
	return &Mock{
		id:     id,
		script: append([]MockScript{}, script...),
		reply:  fallbackReply,
		usage:  model.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
	}
}

// WithUsage overrides the reported token usage.
func (m *Mock) WithUsage(u model.Usage) *Mock { m.usage = u; return m }

// WithLatency adds an artificial delay per call.
func (m *Mock) WithLatency(d time.Duration) *Mock { m.delay = d; return m }

func (m *Mock) ID() string                { return m.id }
func (m *Mock) Kind() config.ProviderKind { return config.ProviderMock }

// Requests returns a copy of every request seen, for assertions.
func (m *Mock) Requests() []model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.Request, len(m.calls))
	copy(out, m.calls)
	return out
}

// RemainingRules reports how many scripted rules are unused.
func (m *Mock) RemainingRules() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.script)
}

// Complete returns the next scripted response.
func (m *Mock) Complete(pc model.ProviderContext, req model.Request) (*model.Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	m.mu.Unlock()

	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-pc.Ctx.Done():
			return nil, core.AbortError("mock")
		}
	}
	if err := pc.Ctx.Err(); err != nil {
		return nil, core.AbortError("mock")
	}

	rule := m.take(req)

	if rule != nil && rule.Error != nil {
		return nil, core.NewError(rule.Error.Code, "mock %s", rule.Error.Code).
			WithRetryable(rule.Error.Retryable)
	}

	reply := m.reply
	var calls []model.ToolCall
	var finish model.FinishReason
	if rule != nil {
		if rule.Reply != "" {
			reply = rule.Reply
		}
		for i, tc := range rule.ToolCalls {
			args := tc.Arguments
			if args == nil {
				args = map[string]any{}
			}
			calls = append(calls, model.ToolCall{
				ID:        fmt.Sprintf("mock_call_%d", i),
				Name:      tc.Name,
				Arguments: args,
			})
		}
		finish = rule.Finish
	}
	if finish == "" {
		if len(calls) > 0 {
			finish = model.FinishToolCalls
		} else {
			finish = model.FinishStop
		}
	}

	m.mu.Lock()
	callNo := len(m.calls)
	usage := m.usage
	m.mu.Unlock()

	return &model.Response{
		ID:           fmt.Sprintf("mock_%d", callNo),
		Model:        req.Model.Model,
		Content:      reply,
		ToolCalls:    calls,
		FinishReason: finish,
		Usage:        usage,
		ProviderID:   m.id,
	}, nil
}

// take removes and returns the first matching rule.
func (m *Mock) take(req model.Request) *MockScript {
	haystack := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == model.RoleUser || req.Messages[i].Role == model.RoleTool {
			haystack = req.Messages[i].Content
			break
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for i, rule := range m.script {
		matched := false
		if rule.Regex {
			re, err := regexp.Compile(rule.Match)
			matched = err == nil && re.MatchString(haystack)
		} else {
			matched = strings.Contains(haystack, rule.Match)
		}
		if matched {
			taken := m.script[i]
			m.script = append(m.script[:i], m.script[i+1:]...)
			return &taken
		}
	}
	return nil
}

// Stream emits the completion as word chunks so streaming paths can be tested.
func (m *Mock) Stream(pc model.ProviderContext, req model.Request) (<-chan model.StreamDelta, <-chan error) {
	deltas := make(chan model.StreamDelta, 16)
	errs := make(chan error, 1)

	go func() {
		defer close(deltas)
		defer close(errs)

		resp, err := m.Complete(pc, req)
		if err != nil {
			errs <- err
			return
		}
		for _, word := range strings.Fields(resp.Content + " ") {
			select {
			case deltas <- model.StreamDelta{Type: "text", Text: word + " "}:
			case <-pc.Ctx.Done():
				errs <- core.AbortError("mock stream")
				return
			}
		}
		u := resp.Usage
		deltas <- model.StreamDelta{Type: "usage", Usage: &u}
		deltas <- model.StreamDelta{Type: "done", Response: resp}
	}()
	return deltas, errs
}

var _ = context.Background
