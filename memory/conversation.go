package memory

import (
	"sync"

	"github.com/corningma/agent-loop/model"
)

// Conversation owns the message history for one run.
//
// Its responsibilities are deliberately small: append messages in a
// provider-valid order, decide when to compact, and track usage.
type Conversation struct {
	mu             sync.Mutex
	system         string
	messages       []model.Message
	usage          model.Usage
	costUSD        float64
	compaction     CompactOptions
	compactions    int
	lastCompaction *CompactResult
}

// ConversationOptions configures a Conversation.
type ConversationOptions struct {
	SystemPrompt string
	Compaction   CompactOptions
}

// NewConversation builds an empty conversation.
func NewConversation(opts ConversationOptions) *Conversation {
	return &Conversation{system: opts.SystemPrompt, compaction: opts.Compaction}
}

// SystemPrompt returns the current system prompt.
func (c *Conversation) SystemPrompt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.system
}

// SetSystemPrompt replaces the system prompt (used for per-run instructions).
func (c *Conversation) SetSystemPrompt(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.system = s
}

// Messages returns a copy of the history.
func (c *Conversation) Messages() []model.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.Message{}, c.messages...)
}

// Usage returns accumulated token usage.
func (c *Conversation) Usage() model.Usage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage
}

// CostUSD returns accumulated cost.
func (c *Conversation) CostUSD() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.costUSD
}

// CompactionCount reports how many compactions have happened.
func (c *Conversation) CompactionCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.compactions
}

// AddUser appends a user message.
func (c *Conversation) AddUser(content string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, model.Message{Role: model.RoleUser, Content: content})
}

// AddAssistant appends an assistant message with optional tool calls.
func (c *Conversation) AddAssistant(content string, toolCalls []model.ToolCall) {
	msg := model.Message{Role: model.RoleAssistant, Content: content}
	if len(toolCalls) > 0 {
		msg.ToolCalls = append([]model.ToolCall{}, toolCalls...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, msg)
}

// AddToolResult appends a tool result for the given call.
func (c *Conversation) AddToolResult(callID, name, content string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, model.Message{
		Role:       model.RoleTool,
		ToolCallID: callID,
		Name:       name,
		Content:    content,
	})
}

// RecordUsage accumulates usage and cost.
func (c *Conversation) RecordUsage(usage model.Usage, costUSD float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usage = c.usage.Add(usage)
	c.costUSD += costUSD
}

// EstimateTokens approximates the size of what would be sent to the provider.
func (c *Conversation) EstimateTokens() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := make([]model.Message, 0, len(c.messages)+1)
	if c.system != "" {
		all = append(all, model.Message{Role: model.RoleSystem, Content: c.system})
	}
	all = append(all, c.messages...)
	return model.EstimateMessagesTokens(all)
}

// MaybeCompact compacts when the estimate exceeds the budget. force bypasses the
// threshold check.
func (c *Conversation) MaybeCompact(force bool) (*CompactResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	all := make([]model.Message, 0, len(c.messages)+1)
	if c.system != "" {
		all = append(all, model.Message{Role: model.RoleSystem, Content: c.system})
	}
	all = append(all, c.messages...)

	if !force && model.EstimateMessagesTokens(all) <= c.compaction.MaxTokens {
		return nil, nil
	}
	result, err := Compact(all, c.compaction)
	if err != nil {
		return nil, err
	}
	if result.DroppedSegments == 0 {
		return nil, nil
	}

	c.messages = c.messages[:0]
	for _, m := range result.Messages {
		if m.Role == model.RoleSystem {
			continue
		}
		c.messages = append(c.messages, m)
	}
	c.lastCompaction = &result
	c.compactions++
	return &result, nil
}

// LastCompaction returns the most recent compaction, if any.
func (c *Conversation) LastCompaction() *CompactResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastCompaction
}

// BuildRequestMessages returns the exact array handed to a provider.
func (c *Conversation) BuildRequestMessages() []model.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]model.Message, 0, len(c.messages)+1)
	if c.system != "" {
		out = append(out, model.Message{Role: model.RoleSystem, Content: c.system})
	}
	out = append(out, c.messages...)
	return out
}

// NewConversationFromSnapshot restores a conversation from persisted state.
func NewConversationFromSnapshot(systemPrompt string, snapshot *Snapshot, compaction CompactOptions) *Conversation {
	c := NewConversation(ConversationOptions{SystemPrompt: systemPrompt, Compaction: compaction})
	if snapshot == nil {
		return c
	}
	c.messages = append([]model.Message{}, snapshot.Messages...)
	c.usage = snapshot.Usage
	c.costUSD = snapshot.CostUSD
	return c
}
