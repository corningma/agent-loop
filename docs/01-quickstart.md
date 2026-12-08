# 01 · 快速开始

从零把一个真实模型接进来，依次验证：单轮问答 → 工具调用 → 防护 → 流程 → 服务化。

---

## 0. 验证环境

```bash
go version          # 需要 >= 1.21
go build ./...
go test ./...       # 期望 11 个包全 ok
go test -race ./... # 期望无 DATA RACE
```

跑一遍内置示例（无需任何 API key，走 mock provider）：

```bash
go run ./cmd/agent-loop eval --suite smoke
```

期望输出末尾 `"score": 1`。

---

## 1. 接入真实模型

### OpenAI（或任何兼容网关）

```yaml
version: 1

providers:
  openai:
    kind: openai
    baseUrl: https://api.openai.com/v1
    apiKeyEnv: OPENAI_API_KEY
    timeout: 60s

models:
  - id: fast
    model: gpt-4o-mini
    provider: openai
    contextWindow: 128000
    maxOutputTokens: 2048
    temperature: 0.1
    pricing: { inputPerMTok: 0.15, outputPerMTok: 0.6 }

agents:
  - id: assistant
    model: fast
    systemPrompt: 你是一个严谨的助手。不知道就说不知道。
    tools: [finish]
```

```bash
export OPENAI_API_KEY=sk-...
go run ./cmd/agent-loop validate --config agent-loop.yaml
go run ./cmd/agent-loop run --agent assistant --message "用一句话解释幂等"
```

### 国内网关 / 私有化

只改 `baseUrl` 和 `apiKeyEnv`：

```yaml
providers:
  qwen:                              # 阿里云百炼
    kind: openai
    baseUrl: https://dashscope.aliyuncs.com/compatible-mode/v1
    apiKeyEnv: DASHSCOPE_API_KEY

  deepseek:
    kind: openai
    baseUrl: https://api.deepseek.com/v1
    apiKeyEnv: DEEPSEEK_API_KEY

  local:                             # 自建 vLLM / Ollama
    kind: openai
    baseUrl: http://vllm.internal:8000/v1
    apiKeyEnv: LOCAL_LLM_KEY           # 内网无鉴权时填任意值
    timeout: 180s
```

### Anthropic

```yaml
providers:
  claude:
    kind: anthropic
    apiKeyEnv: ANTHROPIC_API_KEY
    apiVersion: '2023-06-01'

models:
  - id: claude
    model: claude-sonnet-4-20250514
    provider: claude
    maxOutputTokens: 8192
    pricing: { inputPerMTok: 3, outputPerMTok: 15 }
```

### 多模型降级

```yaml
models:
  - id: primary
    model: gpt-4o
    provider: openai
    fallback: [secondary, tertiary]
  - id: secondary
    model: qwen-plus
    provider: qwen
    fallback: [tertiary]
  - id: tertiary
    model: gpt-4o-mini
    provider: openai
```

| 失败类型 | 行为 |
|---|---|
| 429 限流 / 5xx / 超时 | 按 `retry.attempts` 指数退避重试**同一模型** |
| 401 / 403 / 400 / 404 | **不重试**，立即降级到 `fallback[0]` |
| 整条链失败 | 返回 `PROVIDER_ERROR`，run 标记 `failed` |

---

## 2. 让 agent 调用工具

```go
package main

import (
	"context"
	"fmt"

	"github.com/corningma/agent-loop/tool"
)

type lookupOrderArgs struct {
	OrderID string `json:"orderId" desc:"订单号，例如 A1001" pattern:"^[A-Z][0-9]{4}$"`
}

func LookupOrder(apiBase string) *tool.Registered {
	return tool.Define(tool.Definition[lookupOrderArgs]{
		Name:        "lookup_order",
		Description: "按订单号查询订单状态与金额。订单号形如 A1001。",
		SideEffect:  tool.SideEffectRead,
		// Timeout in nanoseconds; 10s here.
		Timeout: int64(10e9),
		Execute: func(ctx *tool.Context, args lookupOrderArgs) (tool.Result, error) {
			url := fmt.Sprintf("%s/orders/%s", apiBase, args.OrderID)
			// ctx.Ctx carries cancellation: pass it to every downstream call.
			req, _ := http.NewRequestWithContext(ctx.Ctx, http.MethodGet, url, nil)
			req.Header.Set("Authorization", "Bearer "+os.Getenv("CRM_TOKEN"))

			resp, err := http.DefaultClient.Do(req)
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

			var order struct {
				ID       string  `json:"id"`
				Status   string  `json:"status"`
				TotalUSD float64 `json:"totalUsd"`
			}
			json.NewDecoder(resp.Body).Decode(&order)

			return tool.Result{
				// Content goes to the model: keep it short and decision-relevant.
				Content: fmt.Sprintf("订单 %s：状态=%s，金额=$%.2f", order.ID, order.Status, order.TotalUSD),
				// Data goes to your application: never sent to the model.
				Data: order,
			}, nil
		},
	})
}
```

注册：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
	Config: cfg,
	Tools:  []*tool.Registered{LookupOrder(cfg.Custom["crmBaseUrl"].(string))},
})
```

配置里暴露：

```yaml
agents:
  - id: support
    model: fast
    systemPrompt: 你是客服，查订单用 lookup_order。
    tools: [lookup_order, finish]
    policy:
      allow: [lookup_order, finish]   # 硬约束：即使 agent.tools 写错也调不动别的
```

---

## 3. 加防护

```yaml
guardrails:
  - id: pii
    kind: pii
    stage: input
    action: redact          # 打码后继续
    config: { kinds: [email, phone-cn, id-card-cn] }

  - id: injection
    kind: prompt-injection
    stage: input
    action: block           # 直接拒绝
    config: { threshold: 3 }

  - id: leak
    kind: secret-leak
    stage: output
    action: redact
```

验证：

```bash
go run ./cmd/agent-loop run --agent assistant \
  --message "我的手机号 13900001111，帮我查订单" --verbose
```

追踪里 `model.request` 之前的输入应是 `我的手机号 ***11`。

---

## 4. 编排多步流程

Agent 适合「一步决策」；业务流程常常是多步、有条件、要人审。

```go
func RefundReviewFlow() *flow.Definition {
	nodes := []*flow.Node{
		// 确定性步骤：不花 token
		flow.TransformNode("normalise", func(prev any, ctx *flow.Context) (any, error) {
			input, _ := prev.(map[string]any)
			return map[string]any{
				"message":  input["message"],
				"orderId":  input["orderId"],
				"tenant":   ctx.Config["tenant"],
			}, nil
		}),

		// LLM 决策
		flow.AgentNode("classify", "triage", "分类这个工单：${outputs.normalise.message}"),

		// 分支
		flow.BranchNode("route", []flow.Route{
			{
				To: "escalate",
				When: func(prev any, ctx *flow.Context) bool {
					u, _ := eval.Dig(prev, "result.urgency")
					return u == "p0" || u == "p1"
				},
			},
		}, "draft"),

		flow.TransformNode("escalate", func(prev any, ctx *flow.Context) (any, error) {
			return map[string]any{"action": "page_oncall"}, nil
		}),

		// 并发收集
		flow.ParallelNode("gather", "any",
			flow.AgentNode("order", "researcher", "查订单 ${input.orderId}"),
			flow.AgentNode("policy", "researcher", "查退款政策"),
		),

		flow.AgentNode("draft", "writer", "根据 ${outputs.gather.order} 写回复"),

		// 人审
		flow.ApprovalNode("approve", "确认发送这封回复？", "rejected"),

		// 副作用
		flow.ToolNode("send", "http_request", map[string]any{
			"url":    "https://notify.internal/api/send",
			"method": "POST",
			"body":   map[string]any{"text": "${outputs.draft}"},
		}),

		flow.TransformNode("rejected", func(prev any, ctx *flow.Context) (any, error) {
			return map[string]any{"status": "rejected"}, nil
		}),
	}

	// Seq 只串静态 Next；分支/审批节点自己决定去向。
	nodes[0].Next = "classify"
	nodes[1].Next = "route"
	nodes[3].Next = "review"   // escalate
	nodes[4].Next = "draft"
	nodes[5].Next = "approve"
	nodes[6].Next = "send"

	return &flow.Definition{
		Name:  "refund-review",
		Entry: "normalise",
		Nodes: nodes,
	}
}
```

注册并运行：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
	Config: cfg,
	Flows:  []*flow.Definition{RefundReviewFlow()},
})

result, _ := loop.RunFlow(ctx, "refund-review", map[string]any{"orderId": "A1001"}, runtime.FlowOptions{
	Approver: func(ctx context.Context, question string) (bool, error) {
		return askOperatorInSlack(question)   // 你的审批实现
	},
})
fmt.Println(result.Status, result.Trace)
```

---

## 5. 服务化

```go
srv := server.New(loop, cfg.Server, loop.Logger())
http.ListenAndServe(cfg.Server.Addr(), srv.Handler())
```

```bash
# 同步
curl -X POST localhost:8787/v1/runs \
  -H 'content-type: application/json' \
  -d '{"agent":"support","message":"订单 A1001 还没到"}'

# 流式（SSE）
curl -N -X POST localhost:8787/v1/runs \
  -H 'content-type: application/json' \
  -H 'accept: text/event-stream' \
  -d '{"agent":"support","message":"订单 A1001 还没到"}'

# 跑流程
curl -X POST localhost:8787/v1/flows/refund-review/run \
  -H 'content-type: application/json' \
  -d '{"input":{"orderId":"A1001"}}'
```

---

## 6. 下一步

| 想做的事 | 看这里 |
|---|---|
| 理解每个配置项 | [02-configuration.md](02-configuration.md) |
| 接入内部系统 | [04-tools.md](04-tools.md) |
| 编排审批流、批处理 | [05-flows.md](05-flows.md) |
| 上线与容量 | [10-deployment.md](10-deployment.md) |
| 加 CI 质量门禁 | [12-evaluation.md](12-evaluation.md) |
| 从 TS 版迁移 | [14-migration.md](14-migration.md) |
