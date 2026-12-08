// Package model defines the provider abstraction, message types and the router.
package model

import (
	"context"
	"encoding/json"
	"time"

	"github.com/corningma/agent-loop/config"
)

// Role is a message author.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall is one function invocation requested by the model.
type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Arguments is the parsed JSON object. Always non-nil.
	Arguments map[string]any `json:"arguments"`
	// RawArguments preserves the model's bytes for faithful replay.
	RawArguments string `json:"rawArguments,omitempty"`
}

// Message is one entry in the conversation.
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"toolCalls,omitempty"`
	ToolCallID string     `json:"toolCallId,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolSpec is what the model sees about a tool.
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Parameters is a JSON Schema object.
	Parameters map[string]any `json:"parameters"`
}

// Request is one model invocation.
type Request struct {
	Model         config.Model
	Messages      []Message
	Tools         []ToolSpec
	Temperature   *float64
	MaxTokens     int
	StopSequences []string
	JSONMode      bool
	Extra         map[string]any
}

// FinishReason explains why generation stopped.
type FinishReason string

const (
	FinishStop      FinishReason = "stop"
	FinishToolCalls FinishReason = "tool_calls"
	FinishLength    FinishReason = "length"
	FinishFilter    FinishReason = "content_filter"
	FinishError     FinishReason = "error"
)

// Usage reports token consumption.
type Usage struct {
	InputTokens     int `json:"inputTokens"`
	OutputTokens    int `json:"outputTokens"`
	CacheReadTokens int `json:"cacheReadTokens,omitempty"`
	TotalTokens     int `json:"totalTokens"`
}

// Add accumulates usage.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:     u.InputTokens + o.InputTokens,
		OutputTokens:    u.OutputTokens + o.OutputTokens,
		CacheReadTokens: u.CacheReadTokens + o.CacheReadTokens,
		TotalTokens:     u.TotalTokens + o.TotalTokens,
	}
}

// Response is the normalised result of one model call.
type Response struct {
	ID           string          `json:"id"`
	Model        string          `json:"model"`
	Content      string          `json:"content"`
	ToolCalls    []ToolCall      `json:"toolCalls,omitempty"`
	FinishReason FinishReason    `json:"finishReason"`
	Usage        Usage           `json:"usage"`
	LatencyMs    int64           `json:"latencyMs"`
	ProviderID   string          `json:"providerId"`
	Raw          json.RawMessage `json:"-"`
}

// ProviderContext carries per-request cancellation and correlation.
type ProviderContext struct {
	Ctx       context.Context
	RequestID string
}

// Provider is the adapter interface. Implementations must map upstream failures
// onto core.Error with a Code and Retryable flag so the router can decide.
type Provider interface {
	ID() string
	Kind() config.ProviderKind
	Complete(pc ProviderContext, req Request) (*Response, error)
}

// StreamDelta is one chunk of a streamed response.
type StreamDelta struct {
	Type           string // "text" | "tool-call" | "usage" | "done"
	Text           string
	Index          int
	ToolID         string
	ToolName       string
	ArgumentsDelta string
	Usage          *Usage
	Response       *Response
}

// Streamer is optionally implemented by providers that can stream.
type Streamer interface {
	Stream(pc ProviderContext, req Request) (<-chan StreamDelta, <-chan error)
}

// CostUSD computes the price of one call from the model's table.
func CostUSD(m config.Model, u Usage) float64 {
	if m.Pricing == nil {
		return 0
	}
	in := float64(u.InputTokens) / 1_000_000 * m.Pricing.InputPerMTok
	out := float64(u.OutputTokens) / 1_000_000 * m.Pricing.OutputPerMTok
	cache := 0.0
	if u.CacheReadTokens > 0 {
		perM := m.Pricing.CacheReadPerMTok
		if perM == 0 {
			perM = m.Pricing.InputPerMTok
		}
		cache = float64(u.CacheReadTokens) / 1_000_000 * perM
	}
	return in + out + cache
}

// EstimateTokens approximates a token count (~4 bytes/token) for budgeting
// before an exact count is available from the provider.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	// Count runes, not bytes: CJK text is ~1 token per character while ASCII is
	// ~4 characters per token. This split keeps the estimate usable for both.
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}

// EstimateMessagesTokens sums the estimated size of a message list plus a small
// per-message overhead.
func EstimateMessagesTokens(messages []Message) int {
	total := 0
	for _, m := range messages {
		total += 4 + EstimateTokens(m.Content)
		for _, tc := range m.ToolCalls {
			total += EstimateTokens(tc.RawArguments) + EstimateTokens(tc.Name)
		}
	}
	return total
}

// ElapsedMs is a helper for latency reporting.
func ElapsedMs(start time.Time) int64 { return time.Since(start).Milliseconds() }
