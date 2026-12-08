# 11 · 扩展开发

每个可替换部件都是接口。本文给出每类扩展的完整模板。

---

## 1. 自定义 Provider

### 实现接口

```go
package myprovider

import (
	"context"
	"encoding/json"
	"time"

	"github.com/corningma/agent-loop/config"
	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

type Gateway struct {
	id     string
	cfg    config.Provider
	client model.HTTPClient
}

func New(id string, cfg config.Provider, client model.HTTPClient) *Gateway {
	return &Gateway{id: id, cfg: cfg, client: client}
}

func (g *Gateway) ID() string                { return g.id }
func (g *Gateway) Kind() config.ProviderKind { return config.ProviderCustom }

func (g *Gateway) Complete(pc model.ProviderContext, req model.Request) (*model.Response, error) {
	started := time.Now()

	// 用框架的 PostJSON：它已经处理好超时、abort、HTTP 状态映射。
	raw, err := model.PostJSON(pc.Ctx, g.client, model.PostOptions{
		URL:      g.cfg.BaseURL + "/v1/generate",
		Headers:  map[string]string{"authorization": "Bearer " + g.cfg.APIKey},
		Body: map[string]any{
			"model":       req.Model.Model,
			"prompt":      flatten(req.Messages),
			"max_tokens":  req.Model.MaxOutputTokens,
			"temperature": req.Model.Temperature,
		},
		Timeout:  g.cfg.Timeout.Duration,
		Provider: g.id,
	})
	if err != nil {
		// PostJSON 已返回带 core.Code 的错误，router 会自动重试/降级。
		return nil, err
	}

	var parsed struct {
		RequestID string `json:"request_id"`
		Text      string `json:"output_text"`
		Finished  bool   `json:"finished"`
		Usage     struct {
			In  int `json:"input"`
			Out int `json:"output"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, core.Wrap(core.CodeProviderError, err, "%s: decode response", g.id).WithRetryable(true)
	}

	finish := model.FinishStop
	if !parsed.Finished {
		finish = model.FinishLength
	}

	return &model.Response{
		ID:           parsed.RequestID,
		Model:        req.Model.Model,
		Content:      parsed.Text,
		FinishReason: finish,
		Usage: model.Usage{
			InputTokens:  parsed.Usage.In,
			OutputTokens: parsed.Usage.Out,
			TotalTokens:  parsed.Usage.In + parsed.Usage.Out,
		},
		LatencyMs:  time.Since(started).Milliseconds(),
		ProviderID: g.id,
	}, nil
}
```

### 注册

```go
providers := model.NewProviderRegistry()
providers.Register("openai", func(id string, cfg config.Provider) model.Provider {
	return openaiprovider.New(id, cfg, nil)
})
providers.Register("my-gateway", func(id string, cfg config.Provider) model.Provider {
	return myprovider.New(id, cfg, nil)
})
if err := providers.Init(cfg); err != nil {
	return err
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Providers: providers})
```

```yaml
providers:
  gw:
    kind: my-gateway
    baseUrl: https://gateway.internal
    apiKeyEnv: GW_TOKEN
```

自定义 provider 自动获得 router 的重试、降级、成本核算。

### 实现流式

```go
func (g *Gateway) Stream(pc model.ProviderContext, req model.Request) (<-chan model.StreamDelta, <-chan error) {
	deltas := make(chan model.StreamDelta, 32)
	errs := make(chan error, 1)

	go func() {
		defer close(deltas)
		defer close(errs)
		// ... 读上游流，逐块发送
		deltas <- model.StreamDelta{Type: "text", Text: chunk}
		deltas <- model.StreamDelta{Type: "done", Response: final}
	}()
	return deltas, errs
}
```

注意：降级只发生在**第一个 delta 之前**。一旦开始输出，失败不会再切换模型。

---

## 2. 自定义 Tool

见 [04-tools.md](04-tools.md)。补充两个进阶模式。

### 工具工厂（带配置）

```go
type CRM struct {
	baseURL string
	client  *http.Client
}

func NewCRMTools(baseURL string, client *http.Client) []*tool.Registered {
	crm := &CRM{baseURL: baseURL, client: client}

	return []*tool.Registered{
		tool.Define(tool.Definition[lookupArgs]{
			Name:        "crm_lookup_order",
			Description: "按订单号查询订单。订单号形如 A1001。",
			SideEffect:  tool.SideEffectRead,
			Execute:     crm.lookup,
		}),
		tool.Define(tool.Definition[noteArgs]{
			Name:        "crm_create_note",
			Description: "在订单上追加一条内部备注。仅用于记录，不通知客户。",
			SideEffect:  tool.SideEffectWrite,
			Execute:     crm.createNote,
		}),
	}
}

func (c *CRM) lookup(ctx *tool.Context, args lookupArgs) (tool.Result, error) {
	req, _ := http.NewRequestWithContext(ctx.Ctx, http.MethodGet,
		c.baseURL+"/orders/"+url.PathEscape(args.OrderID), nil)
	resp, err := c.client.Do(req)
	if err != nil {
		return tool.Result{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return tool.Result{Content: "订单不存在: " + args.OrderID, IsError: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return tool.Result{Content: fmt.Sprintf("CRM HTTP %d", resp.StatusCode), IsError: true}, nil
	}

	var order Order
	if err := json.NewDecoder(resp.Body).Decode(&order); err != nil {
		return tool.Result{}, err
	}
	return tool.Result{
		Content: fmt.Sprintf("订单 %s：状态=%s，金额=$%.2f", order.ID, order.Status, order.TotalUSD),
		Data:    order,
	}, nil
}
```

### 工具内读业务配置

```go
Execute: func(ctx *tool.Context, args refundArgs) (tool.Result, error) {
	cfg, _ := ctx.Config["refund"].(map[string]any)
	autoLimit, _ := cfg["autoApproveUnderUsd"].(float64)

	if args.AmountUSD > autoLimit {
		ok, err := ctx.RequestApproval(tool.ApprovalRequest{
			ToolName: "refund_order",
			Args:     map[string]any{"orderId": args.OrderID, "amountUsd": args.AmountUSD},
			Reason:   fmt.Sprintf("退款 $%.2f 超过自动审批限额 $%.2f", args.AmountUSD, autoLimit),
		})
		if err != nil || !ok {
			return tool.Result{Content: "审批未通过，未执行退款", IsError: true}, nil
		}
	}
	// 执行
}
```

---

## 3. 自定义 Guardrail

```go
type allowlistGuardrail struct {
	guardrail.Base
	topics []string
}

func TopicAllowlist(topics []string) guardrail.Guardrail {
	return &allowlistGuardrail{
		Base: guardrail.Base{
			IDValue:     "topic-allowlist",
			StageValue:  config.StageInput,
			ActionValue: config.ActionBlock,
		},
		topics: topics,
	}
}

func (g *allowlistGuardrail) Check(ctx context.Context, s guardrail.Subject) (guardrail.Verdict, error) {
	if len([]rune(s.Text)) <= 200 {
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}
	for _, t := range g.topics {
		if strings.Contains(s.Text, t) {
			return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
		}
	}
	return guardrail.Verdict{
		Decision: guardrail.DecisionBlock,
		Reason:   "问题超出支持范围",
	}, nil
}
```

### 带缓存的 LLM 检测

```go
type semanticGuardrail struct {
	guardrail.Base
	policy string
	calls  func(ctx context.Context, prompt string) (bool, string, error)
	cache  sync.Map
}

func (g *semanticGuardrail) Check(ctx context.Context, s guardrail.Subject) (guardrail.Verdict, error) {
	key := g.policy + ":" + truncate(s.Text, 500)
	if cached, ok := g.cache.Load(key); ok {
		if cached.(bool) {
			return guardrail.Verdict{Decision: guardrail.DecisionBlock, Reason: "cached: violates policy"}, nil
		}
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}

	violated, why, err := g.calls(ctx, "策略："+g.policy+"\n\n文本：\n"+s.Text)
	if err != nil {
		return guardrail.Verdict{}, err   // pipeline 会转成 block（fail closed）
	}
	g.cache.Store(key, violated)

	if violated {
		return guardrail.Verdict{Decision: guardrail.DecisionBlock, Reason: why}, nil
	}
	return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
}
```

注册到配置工厂（让 YAML 能写 `kind: semantic`）：

```go
guardrailbuiltin.Factories["semantic"] = func(cfg map[string]any) guardrail.Guardrail {
	policy, _ := cfg["policy"].(string)
	return TopicAllowlist(...)   // 或 semanticGuardrail
}
```

---

## 4. 自定义存储

### RunStore（快照）

```go
type RedisStore struct {
	rdb *redis.Client
	ttl time.Duration
}

func (s *RedisStore) Load(runID string) (*memory.Snapshot, error) {
	raw, err := s.rdb.Get(context.Background(), "run:"+runID).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, core.Wrap(core.CodeCheckpointInvalid, err, "redis get")
	}
	var snap memory.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, core.Wrap(core.CodeCheckpointInvalid, err, "decode snapshot")
	}
	return &snap, nil
}

func (s *RedisStore) Save(snap *memory.Snapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return s.rdb.Set(context.Background(), "run:"+snap.RunID, raw, s.ttl).Err()
}

func (s *RedisStore) List() ([]string, error) {
	keys, err := s.rdb.Keys(context.Background(), "run:*").Result()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strings.TrimPrefix(k, "run:"))
	}
	return out, nil
}

func (s *RedisStore) Delete(runID string) error {
	return s.rdb.Del(context.Background(), "run:"+runID).Err()
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Store: &RedisStore{rdb: rdb, ttl: 7 * 24 * time.Hour}})
```

### LongTermStore（语义检索）

```go
type PgVectorStore struct {
	pool     *pgxpool.Pool
	embedder func(ctx context.Context, text string) ([]float32, error)
}

func (s *PgVectorStore) Add(e memory.LongTermEntry) (memory.LongTermEntry, error) {
	vec, err := s.embedder(context.Background(), e.Text)
	if err != nil {
		return memory.LongTermEntry{}, err
	}
	err = s.pool.QueryRow(context.Background(),
		`insert into memories (id, text, tags, created_at, embedding)
		 values ($1,$2,$3,$4,$5) returning seq`,
		e.ID, e.Text, e.Tags, e.CreatedAt, pgvector.NewVector(vec),
	).Scan(&e.Seq)
	return e, err
}

func (s *PgVectorStore) Search(query string, limit int) ([]memory.LongTermEntry, error) {
	vec, err := s.embedder(context.Background(), query)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(context.Background(),
		`select id, text, tags, created_at, seq from memories
		 order by embedding <=> $1 limit $2`,
		pgvector.NewVector(vec), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// ... scan
}
```

---

## 5. 自定义审批

```go
func SlackApprover(slack *slack.Client) runner.ApprovalFunc {
	return func(ctx context.Context, req runner.ApprovalRequest) (bool, error) {
		msg, err := slack.PostMessageContext(ctx, "#approvals", slack.MsgOptionBlocks(
			slack.NewSectionBlock(slack.NewTextBlockObject("mrkdwn",
				fmt.Sprintf("*%s* — %s\n```%s```", req.ToolName, req.Reason, mustJSON(req.Args)), false, false), nil, nil),
			slack.NewActionBlock("approval:"+req.RunID,
				slack.NewButtonBlockElement("approve", req.RunID,
					slack.NewTextBlockObject("plain_text", "通过", false, false)).WithStyle("primary"),
				slack.NewButtonBlockElement("reject", req.RunID,
					slack.NewTextBlockObject("plain_text", "拒绝", false, false)).WithStyle("danger"),
			),
		))
		if err != nil {
			return false, err
		}

		// 等待反应/点击，带超时
		decision, err := waitForAction(ctx, slack, msg.Timestamp, 30*time.Minute)
		if err != nil {
			return false, err   // 超时 → 拒绝
		}
		return decision == "approve", nil
	}
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Approvals: SlackApprover(slack)})
```

---

## 6. 自定义流程节点类型

框架内置 9 种节点。要加新的（比如「调用 Temporal 工作流」），改三处：

**1. `flow/types.go`** — 加 `Kind`：

```go
const KindTemporal Kind = "temporal"
```

**2. `flow/executor.go`** — 在 `runOnce` 的 switch 里加分支：

```go
case KindTemporal:
	output, innerErr = e.runTemporal(&childCtx, node)
```

```go
func (e *Executor) runTemporal(ctx *Context, node *Node) (any, error) {
	args, missing := flow.RenderValue(node.SubInput(ctx), flow.ScopeOf(ctx))
	if err := flow.AssertNoMissing(missing, "temporal node"); err != nil {
		return nil, err
	}
	handle, err := temporal.StartWorkflow(ctx.Ctx, node.Flow, args)
	if err != nil {
		return nil, core.Wrap(core.CodeFlowNodeFailed, err, "temporal node %q", node.ID)
	}
	return handle.Get(ctx.Ctx, nil)
}
```

**3. `flow/registry.go`** — 在 `Validate` 里加 case（如需校验额外字段）。

不需要改任何其他文件。`Executor` 的其余逻辑（重试、超时、`OnErrorNext`、
`Trace`、事件）自动生效。

---

## 7. 自定义 HTTP 路由

`server.Handler()` 返回 `http.Handler`，可以再包一层：

```go
mux := http.NewServeMux()
mux.Handle("/v1/", agentHandler)                  // 框架的
mux.Handle("/metrics", promhttp.Handler())        // 自己的
mux.HandleFunc("/internal/warmup", warmup)

http.ListenAndServe(":8787", withRequestID(withLogging(mux)))
```

或者完全自己写路由，只调 `loop`：

```go
app.Post("/api/support", func(c *fiber.Ctx) error {
	result, err := loop.Run(c.Context(), "support", runner.Input{
		Message: string(c.Body()),
		Inputs:  map[string]any{"tenant": c.Get("X-Tenant")},
		Meta:    map[string]any{"userId": c.Locals("userID")},
	}, runtime.RunOptions{})
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	return c.JSON(fiber.Map{
		"reply":      result.Output,
		"confidence": eval.MustDig(result.Structured, "result.confidence"),
	})
})
```

---

## 8. 程序化装配（多租户）

`runtime.New` 接受现成部件，可以在不读配置文件的情况下完全程序化：

```go
func buildTenantLoop(tenant Tenant) (*runtime.Loop, error) {
	cfg := config.NewDefaults()
	cfg.Providers = map[string]config.Provider{
		"openai": {Kind: config.ProviderOpenAI, APIKey: tenant.APIKey},
	}
	cfg.Models = []config.Model{{
		ID: "fast", Model: tenant.Model, Provider: "openai",
		ContextWindow: 128_000, MaxOutputTokens: 2048,
	}}
	cfg.Agents = []config.Agent{{
		ID:           "assistant",
		Model:        "fast",
		SystemPrompt: tenant.Prompt,
		Tools:        tenant.AllowedTools,
		Policy:       config.Policy{Allow: tenant.AllowedTools},
		Budget:       config.Budget{MaxTurns: 6, MaxCostUSD: tenant.MonthlyLimitUSD},
	}}
	if err := config.Validate(&cfg); err != nil {
		return nil, err
	}

	tools := tool.NewRegistry()
	for _, t := range tenant.Tools {
		if err := tools.TryRegister(t); err != nil {
			return nil, err
		}
	}

	return runtime.Build(runtime.BuildOptions{
		Config:   &cfg,
		Tools:    nil,
		Builtins: &toolbuiltin.Options{Control: true, Scratchpad: true},
		Logger:   core.NewLogger(core.LoggerOptions{JSON: true, Bindings: map[string]any{"tenant": tenant.ID}}),
	})
}
```

用途：SaaS 场景下每个租户独立配置、独立预算、独立工具集，
但共享同一份进程和 provider 连接池。

---

## 9. 嵌入到现有 Go 服务

最常见的方式：不启 `server`，直接调 `loop`。

```go
type SupportService struct {
	loop *runtime.Loop
}

func NewSupportService(cfg *config.Config) (*SupportService, error) {
	loop, err := runtime.Build(runtime.BuildOptions{
		Config:   cfg,
		Tools:    tools.All(),
		Flows:    flows.All(),
		Builtins: &toolbuiltin.Options{Control: true, Scratchpad: true},
		Approvals: func(ctx context.Context, req runner.ApprovalRequest) (bool, error) {
			return s.internalApproval(ctx, req)
		},
	})
	if err != nil {
		return nil, err
	}
	return &SupportService{loop: loop}, nil
}

func (s *SupportService) Classify(ctx context.Context, msg string) (*Classification, error) {
	result, err := s.loop.Run(ctx, "triage", runner.Input{
		Message: msg,
		Meta:    map[string]any{"source": "webhook"},
	}, runtime.RunOptions{})
	if err != nil {
		return nil, err
	}
	if result.Status != runner.StatusCompleted {
		return nil, fmt.Errorf("triage failed: %s", result.Error.Message)
	}

	// Structured 是 JSON 形状（map[string]any），可以直接取值
	raw, ok := result.Structured.(map[string]any)["result"].(map[string]any)
	if !ok {
		return nil, errors.New("agent did not return structured output")
	}
	return &Classification{
		Category: raw["category"].(string),
		Urgency:  raw["urgency"].(string),
	}, nil
}
```

生命周期：`loop.Close()` 在服务关闭时调用（刷新 tracer）。
`Loop` 本身可安全并发使用。
