package providers

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// Anthropic implements the Messages API (also works with gateways that proxy it).
type Anthropic struct {
	id     string
	cfg    config.Provider
	client model.HTTPClient
}

// NewAnthropic builds the adapter.
func NewAnthropic(id string, cfg config.Provider, client model.HTTPClient) *Anthropic {
	if client == nil {
		client = defaultHTTPClient
	}
	return &Anthropic{id: id, cfg: cfg, client: client}
}

func (p *Anthropic) ID() string                { return p.id }
func (p *Anthropic) Kind() config.ProviderKind { return config.ProviderAnthropic }

func (p *Anthropic) url() string {
	base := p.cfg.BaseURL
	if base == "" {
		base = "https://api.anthropic.com/v1"
	}
	return strings.TrimRight(base, "/") + "/messages"
}

func (p *Anthropic) headers() map[string]string {
	h := map[string]string{}
	for k, v := range p.cfg.Headers {
		h[k] = v
	}
	version := p.cfg.APIVersion
	if version == "" {
		version = "2023-06-01"
	}
	h["anthropic-version"] = version
	if p.cfg.APIKey != "" {
		h["x-api-key"] = p.cfg.APIKey
	}
	return h
}

func (p *Anthropic) body(req model.Request) map[string]any {
	system, messages := toAnthropicMessages(req.Messages)

	temperature := req.Model.Temperature
	if req.Temperature != nil {
		temperature = *req.Temperature
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = req.Model.MaxOutputTokens
	}

	body := map[string]any{
		"model":       req.Model.Model,
		"messages":    messages,
		"max_tokens":  maxTokens,
		"temperature": temperature,
	}
	if system != "" {
		body["system"] = system
	}
	if len(req.StopSequences) > 0 {
		body["stop_sequences"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": t.Parameters,
			})
		}
		body["tools"] = tools
	}
	for k, v := range p.cfg.ExtraBody {
		body[k] = v
	}
	for k, v := range req.Extra {
		body[k] = v
	}
	return body
}

// Complete executes one request.
func (p *Anthropic) Complete(pc model.ProviderContext, req model.Request) (*model.Response, error) {
	started := time.Now()
	raw, err := model.PostJSON(pc.Ctx, p.client, model.PostOptions{
		URL:      p.url(),
		Headers:  p.headers(),
		Body:     p.body(req),
		Timeout:  p.cfg.Timeout.Duration,
		Provider: p.id,
		MaxBytes: 8 << 20,
	})
	if err != nil {
		return nil, err
	}

	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, core.Wrap(core.CodeProviderError, err, "%s: decode response", p.id).WithRetryable(true)
	}

	var text strings.Builder
	calls := []model.ToolCall{}
	for i, block := range parsed.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			id := block.ID
			if id == "" {
				id = fmt.Sprintf("toolu_%d", i)
			}
			var args map[string]any
			if len(block.Input) > 0 {
				_ = json.Unmarshal(block.Input, &args)
			}
			if args == nil {
				args = map[string]any{}
			}
			calls = append(calls, model.ToolCall{
				ID:           id,
				Name:         block.Name,
				Arguments:    args,
				RawArguments: string(block.Input),
			})
		}
	}

	usage := model.Usage{
		InputTokens:  parsed.Usage.InputTokens,
		OutputTokens: parsed.Usage.OutputTokens,
		TotalTokens:  parsed.Usage.InputTokens + parsed.Usage.OutputTokens,
	}
	finish := model.MapFinishReason(parsed.StopReason)
	if len(calls) > 0 {
		finish = model.FinishToolCalls
	}
	id := parsed.ID
	if id == "" {
		id = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	name := parsed.Model
	if name == "" {
		name = req.Model.Model
	}

	return &model.Response{
		ID:           id,
		Model:        name,
		Content:      text.String(),
		ToolCalls:    calls,
		FinishReason: finish,
		Usage:        usage,
		LatencyMs:    time.Since(started).Milliseconds(),
		ProviderID:   p.id,
		Raw:          raw,
	}, nil
}

// toAnthropicMessages splits the system prompt out and groups tool results into
// user turns, which is what the Messages API requires.
func toAnthropicMessages(messages []model.Message) (string, []map[string]any) {
	var systemParts []string
	out := make([]map[string]any, 0, len(messages))

	for _, m := range messages {
		switch m.Role {
		case model.RoleSystem:
			systemParts = append(systemParts, m.Content)

		case model.RoleTool:
			out = append(out, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				}},
			})

		case model.RoleAssistant:
			if len(m.ToolCalls) > 0 {
				blocks := make([]map[string]any, 0, len(m.ToolCalls)+1)
				if m.Content != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
				}
				for _, tc := range m.ToolCalls {
					input := tc.Arguments
					if input == nil {
						input = map[string]any{}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    tc.ID,
						"name":  tc.Name,
						"input": input,
					})
				}
				out = append(out, map[string]any{"role": "assistant", "content": blocks})
				continue
			}
			out = append(out, map[string]any{"role": "assistant", "content": m.Content})

		default:
			out = append(out, map[string]any{"role": string(m.Role), "content": m.Content})
		}
	}
	return strings.Join(systemParts, "\n\n"), out
}
