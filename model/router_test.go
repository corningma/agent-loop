package model_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/enterprise/agentloop/config"
	"github.com/enterprise/agentloop/core"
	"github.com/enterprise/agentloop/model"
	"github.com/enterprise/agentloop/model/providers"
)

func testModel(over map[string]any) config.Model {
	m := config.Model{
		ID: "m", Model: "upstream", Provider: "p",
		ContextWindow: 1000, MaxOutputTokens: 100,
	}
	if v, ok := over["id"].(string); ok {
		m.ID = v
	}
	if v, ok := over["provider"].(string); ok {
		m.Provider = v
	}
	if v, ok := over["fallback"].([]string); ok {
		m.Fallback = v
	}
	return m
}

func providerCfg() config.Provider {
	return config.Provider{Kind: config.ProviderOpenAI, Timeout: config.Duration{Duration: 5 * time.Second}}
}

func TestRetriesRetryableErrors(t *testing.T) {
	mock := providers.NewMock("p", []providers.MockScript{
		{Match: "go", Error: &providers.MockError{Code: core.CodeProviderError, Retryable: true}},
		{Match: "go", Reply: "second time lucky"},
	}, "")

	registry := model.NewProviderRegistry()
	registry.Set("p", mock)
	router := model.NewRouter(model.NewModelRegistry([]config.Model{testModel(nil)}), registry)

	res, err := router.Complete(model.Request{
		Model:    testModel(nil),
		Messages: []model.Message{{Role: model.RoleUser, Content: "go"}},
	}, model.RouteOptions{
		Ctx:   context.Background(),
		Retry: core.RetryPolicy{Attempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.Response.Content != "second time lucky" {
		t.Errorf("content = %q", res.Response.Content)
	}
	if res.Attempts != 2 {
		t.Errorf("attempts = %d", res.Attempts)
	}
}

func TestFallsBackWhenPrimaryFailsHard(t *testing.T) {
	mock := providers.NewMock("p", []providers.MockScript{
		{Match: "go", Error: &providers.MockError{Code: core.CodeProviderError, Retryable: false}},
		{Match: "go", Reply: "from secondary"},
	}, "")

	registry := model.NewProviderRegistry()
	registry.Set("p", mock)

	primary := testModel(map[string]any{"id": "primary", "fallback": []string{"secondary"}})
	secondary := testModel(map[string]any{"id": "secondary"})
	router := model.NewRouter(model.NewModelRegistry([]config.Model{primary, secondary}), registry)

	fellBack := ""
	res, err := router.Complete(model.Request{
		Model:    primary,
		Messages: []model.Message{{Role: model.RoleUser, Content: "go"}},
	}, model.RouteOptions{
		Ctx:           context.Background(),
		Retry:         core.RetryPolicy{Attempts: 1},
		AllowFallback: true,
		Hooks: model.RouteHooks{
			OnFallback: func(from, to string, err error) { fellBack = from + "->" + to },
		},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.ModelID != "secondary" {
		t.Errorf("model = %s", res.ModelID)
	}
	if fellBack != "primary->secondary" {
		t.Errorf("fallback hook = %q", fellBack)
	}
}

func TestAllModelsFailingYieldsClassifiedError(t *testing.T) {
	mock := providers.NewMock("p", []providers.MockScript{
		{Match: "go", Error: &providers.MockError{Code: core.CodeProviderError, Retryable: false}},
	}, "")
	registry := model.NewProviderRegistry()
	registry.Set("p", mock)
	router := model.NewRouter(model.NewModelRegistry([]config.Model{testModel(nil)}), registry)

	_, err := router.Complete(model.Request{
		Model:    testModel(nil),
		Messages: []model.Message{{Role: model.RoleUser, Content: "go"}},
	}, model.RouteOptions{Ctx: context.Background(), Retry: core.RetryPolicy{Attempts: 1}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if core.CodeOf(err) != core.CodeProviderError {
		t.Errorf("code = %s", core.CodeOf(err))
	}
}

func TestCostComesFromPricingTable(t *testing.T) {
	mock := providers.NewMock("p", []providers.MockScript{{Match: "go", Reply: "x"}}, "").
		WithUsage(model.Usage{InputTokens: 1_000_000, OutputTokens: 0, TotalTokens: 1_000_000})
	registry := model.NewProviderRegistry()
	registry.Set("p", mock)

	m := testModel(nil)
	m.Pricing = &config.Pricing{InputPerMTok: 2, OutputPerMTok: 10}
	router := model.NewRouter(model.NewModelRegistry([]config.Model{m}), registry)

	res, err := router.Complete(model.Request{
		Model:    m,
		Messages: []model.Message{{Role: model.RoleUser, Content: "go"}},
	}, model.RouteOptions{Ctx: context.Background(), Retry: core.RetryPolicy{Attempts: 1}})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if diff := res.CostUSD - 2.0; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost = %v, want 2.0", res.CostUSD)
	}
}

func TestChainIsDeduplicatedAndCycleSafe(t *testing.T) {
	a := testModel(map[string]any{"id": "a", "fallback": []string{"b"}})
	b := testModel(map[string]any{"id": "b", "fallback": []string{"a"}})
	registry := model.NewModelRegistry([]config.Model{a, b})

	chain := registry.Chain("a", 4)
	if len(chain) != 2 {
		t.Fatalf("chain = %d entries: %v", len(chain), chain)
	}
	if chain[0].ID != "a" || chain[1].ID != "b" {
		t.Errorf("chain order = %v", chain)
	}
}

// --- provider wire-format tests -------------------------------------------

type fakeClient struct {
	status   int
	body     string
	header   http.Header
	last     *http.Request
	lastBody string
}

func (f *fakeClient) Do(r *http.Request) (*http.Response, error) {
	f.last = r
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		f.lastBody = string(raw)
		r.Body = io.NopCloser(strings.NewReader(f.lastBody))
	}
	header := f.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: f.status,
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Header:     header,
		Request:    r,
	}, nil
}

func TestOpenAIParsesToolCalls(t *testing.T) {
	body := `{
	  "id":"x","model":"upstream","choices":[{"message":{
	    "content":"hello",
	    "tool_calls":[{"id":"c1","function":{"name":"echo","arguments":"{\"a\":2}"}}]
	  },"finish_reason":"tool_calls"}],
	  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
	}`
	client := &fakeClient{status: 200, body: body}
	p := providers.NewOpenAI("p", providerCfg(), client)

	res, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Model:    testModel(nil),
		Messages: []model.Message{{Role: model.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.Content != "hello" {
		t.Errorf("content = %q", res.Content)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "echo" {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if res.ToolCalls[0].Arguments["a"] != float64(2) {
		t.Errorf("arguments = %v", res.ToolCalls[0].Arguments)
	}
	if res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 5 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if res.FinishReason != model.FinishToolCalls {
		t.Errorf("finish = %s", res.FinishReason)
	}
}

func TestOpenAIMapsRateLimit(t *testing.T) {
	client := &fakeClient{status: 429, body: `{"error":{"message":"slow down"}}`}
	p := providers.NewOpenAI("p", providerCfg(), client)
	_, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{Model: testModel(nil)})
	if err == nil {
		t.Fatal("expected an error")
	}
	if core.CodeOf(err) != core.CodeProviderRateLimit {
		t.Errorf("code = %s", core.CodeOf(err))
	}
	var ae *core.Error
	if asErr(err, &ae) && !ae.Retryable {
		t.Error("rate limit must be retryable")
	}
}

func TestOpenAIAuthFailureIsNotRetryable(t *testing.T) {
	client := &fakeClient{status: 401, body: `{"error":{"message":"bad key"}}`}
	p := providers.NewOpenAI("p", providerCfg(), client)
	_, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{Model: testModel(nil)})
	var ae *core.Error
	if !asErr(err, &ae) {
		t.Fatalf("err = %v", err)
	}
	if ae.Retryable {
		t.Error("auth failure must not be retryable")
	}
}

func TestAnthropicSplitsSystemAndMapsToolUse(t *testing.T) {
	body := `{
	  "id":"msg_1","model":"claude",
	  "content":[{"type":"text","text":"thinking"},{"type":"tool_use","id":"tu1","name":"echo","input":{"a":3}}],
	  "stop_reason":"tool_use",
	  "usage":{"input_tokens":8,"output_tokens":4}
	}`
	client := &fakeClient{status: 200, body: body}
	p := providers.NewAnthropic("p", config.Provider{Kind: config.ProviderAnthropic, APIKey: "k", Timeout: config.Duration{Duration: 5 * time.Second}}, client)

	res, err := p.Complete(model.ProviderContext{Ctx: context.Background()}, model.Request{
		Model:    testModel(nil),
		Messages: []model.Message{{Role: model.RoleSystem, Content: "be terse"}, {Role: model.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.Content != "thinking" {
		t.Errorf("content = %q", res.Content)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "tu1" {
		t.Fatalf("tool calls = %+v", res.ToolCalls)
	}
	if res.FinishReason != model.FinishToolCalls {
		t.Errorf("finish = %s", res.FinishReason)
	}

	// The system prompt must go into its own field, not the messages array.
	var sent map[string]any
	if err := json.Unmarshal([]byte(bodyOf(t, client)), &sent); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if sent["system"] != "be terse" {
		t.Errorf("system = %v", sent["system"])
	}
	messages, _ := sent["messages"].([]any)
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		if m["role"] == "system" {
			t.Error("system role must not appear in messages for Anthropic")
		}
	}
}

func bodyOf(t *testing.T, c *fakeClient) string {
	t.Helper()
	if c.last == nil {
		return ""
	}
	return c.lastBody
}

func asErr(err error, target **core.Error) bool {
	if e, ok := err.(*core.Error); ok {
		*target = e
		return true
	}
	return false
}
