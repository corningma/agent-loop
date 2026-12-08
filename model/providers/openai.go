// Package providers contains concrete model adapters.
package providers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// OpenAI implements the chat.completions protocol. It also works with Azure
// OpenAI (via BaseURL), vLLM, Ollama, DeepSeek, Moonshot, Qwen compatible mode,
// LiteLLM and any gateway speaking the same shape.
type OpenAI struct {
	id     string
	cfg    config.Provider
	client model.HTTPClient
	now    func() time.Time
}

// NewOpenAI builds the adapter.
func NewOpenAI(id string, cfg config.Provider, client model.HTTPClient) *OpenAI {
	if client == nil {
		client = defaultHTTPClient
	}
	return &OpenAI{id: id, cfg: cfg, client: client, now: time.Now}
}

func (p *OpenAI) ID() string                { return p.id }
func (p *OpenAI) Kind() config.ProviderKind { return config.ProviderOpenAI }

func (p *OpenAI) url() string {
	base := p.cfg.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return strings.TrimRight(base, "/") + "/chat/completions"
}

func (p *OpenAI) headers() map[string]string {
	h := map[string]string{}
	for k, v := range p.cfg.Headers {
		h[k] = v
	}
	if p.cfg.APIKey != "" {
		h["authorization"] = "Bearer " + p.cfg.APIKey
	}
	return h
}

func (p *OpenAI) body(req model.Request) map[string]any {
	messages := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		messages = append(messages, toOpenAIMessage(m))
	}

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
		"temperature": temperature,
		"max_tokens":  maxTokens,
		"stream":      false,
	}
	if len(req.StopSequences) > 0 {
		body["stop"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			})
		}
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	if req.JSONMode {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
	for k, v := range p.cfg.ExtraBody {
		body[k] = v
	}
	for k, v := range req.Extra {
		body[k] = v
	}
	return body
}

// Complete executes one non-streaming request.
func (p *OpenAI) Complete(pc model.ProviderContext, req model.Request) (*model.Response, error) {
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
	return p.parse(raw, req, time.Since(started))
}

type openAIResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
			Refusal *string `json:"refusal"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

func (p *OpenAI) parse(raw []byte, req model.Request, latency time.Duration) (*model.Response, error) {
	var parsed openAIResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, core.Wrap(core.CodeProviderError, err, "%s: decode response", p.id).WithRetryable(true)
	}
	if len(parsed.Choices) == 0 {
		return nil, core.NewError(core.CodeProviderError, "%s: response contained no choices", p.id).
			WithRetryable(true).WithDetails(map[string]any{"preview": truncate(string(raw), 500)})
	}

	choice := parsed.Choices[0]
	content := ""
	if choice.Message.Content != nil {
		content = *choice.Message.Content
	}

	calls := make([]model.ToolCall, 0, len(choice.Message.ToolCalls))
	for i, tc := range choice.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		calls = append(calls, model.ToolCall{
			ID:           id,
			Name:         tc.Function.Name,
			Arguments:    model.SafeParseJSON(tc.Function.Arguments),
			RawArguments: tc.Function.Arguments,
		})
	}

	usage := model.Usage{
		InputTokens:     parsed.Usage.PromptTokens,
		OutputTokens:    parsed.Usage.CompletionTokens,
		CacheReadTokens: parsed.Usage.PromptTokensDetails.CachedTokens,
		TotalTokens:     parsed.Usage.TotalTokens,
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}

	finish := model.MapFinishReason(choice.FinishReason)
	if len(calls) > 0 {
		finish = model.FinishToolCalls
	}

	id := parsed.ID
	if id == "" {
		id = fmt.Sprintf("resp_%d", time.Now().UnixNano())
	}
	name := parsed.Model
	if name == "" {
		name = req.Model.Model
	}

	return &model.Response{
		ID:           id,
		Model:        name,
		Content:      content,
		ToolCalls:    calls,
		FinishReason: finish,
		Usage:        usage,
		LatencyMs:    latency.Milliseconds(),
		ProviderID:   p.id,
		Raw:          raw,
	}, nil
}

// toOpenAIMessage converts an internal message to the wire format.
func toOpenAIMessage(m model.Message) map[string]any {
	switch m.Role {
	case model.RoleTool:
		return map[string]any{"role": "tool", "tool_call_id": m.ToolCallID, "content": m.Content}
	case model.RoleAssistant:
		if len(m.ToolCalls) > 0 {
			calls := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				args := tc.RawArguments
				if args == "" {
					b, _ := json.Marshal(tc.Arguments)
					args = string(b)
				}
				calls = append(calls, map[string]any{
					"id":       tc.ID,
					"type":     "function",
					"function": map[string]any{"name": tc.Name, "arguments": args},
				})
			}
			content := any(m.Content)
			if m.Content == "" {
				content = nil
			}
			return map[string]any{"role": "assistant", "content": content, "tool_calls": calls}
		}
	}
	return map[string]any{"role": string(m.Role), "content": m.Content}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// defaultHTTPClient is shared so connections are pooled across providers.
// Timeouts are applied per request through context, not on the client, so a
// streaming call is not cut off by a global deadline.
var defaultHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	},
}
