# 14 · 从 TypeScript 版迁移

配置格式、HTTP 协议、事件模型**完全一致**。差异只在代码 API。
两版可以并存：Go 做在线服务，TS 做前端侧原型。

---

## 对照表：核心 API

| TypeScript | Go |
|---|---|
| `loadConfig({ path })` | `config.Load(config.LoadOptions{Path: p})` |
| `createAgentLoop({ config, tools, flows })` | `runtime.Build(runtime.BuildOptions{Config, Tools, Flows})` |
| `loop.run(agentId, { message })` | `loop.Run(ctx, agentID, runner.Input{Message: m}, runtime.RunOptions{})` |
| `loop.runFlow(name, input, { approver })` | `loop.RunFlow(ctx, name, input, runtime.FlowOptions{Approver: f})` |
| `loop.resume(runId)` | `loop.Resume(ctx, runID, runner.Input{}, runtime.RunOptions{})` |
| `loop.getSnapshot(runId)` | `loop.Snapshot(runID)` |
| `loop.check(text, stage)` | `loop.Check(ctx, text, stage)` |
| `loop.remember(text, tags)` | `loop.Remember(memory.LongTermEntry{Text: t, Tags: g})` |
| `loop.recall(query, limit)` | `loop.Recall(query, limit)` |
| `loop.close()` | `loop.Close()` |

---

## 对照表：类型

| TypeScript | Go |
|---|---|
| `RunResult` | `runner.Result` |
| `RunResult.status: 'completed'` | `runner.StatusCompleted` |
| `RunResult.output` | `Result.Output` |
| `RunResult.structured` | `Result.Structured`（`any`，JSON 形状）|
| `RunResult.toolCalls[]` | `Result.ToolCalls []ToolCallRecord` |
| `RunResult.usage` | `Result.Usage model.Usage` |
| `RunResult.costUsd` | `Result.CostUSD` |
| `RunResult.error.code` | `Result.Error.Code`（string） |
| `FlowRunResult` | `flow.RunResult` |
| `BaseEvent` | `core.Event` |
| `AgentError.code` | `core.Error.Code`（`core.Code`） |
| `ToolDefinition<S>` | `tool.Definition[T]` |
| `ToolResult` | `tool.Result` |
| `Guardrail` | `guardrail.Guardrail` |
| `ConversationStore` | `memory.RunStore` |
| `LongTermStore` | `memory.LongTermStore` |

---

## 工具迁移

**TypeScript**

```ts
const lookupOrder = defineTool({
  name: 'lookup_order',
  description: '按订单号查询订单。',
  sideEffect: 'read',
  schema: z.object({
    orderId: z.string().describe('订单号，例如 A1001'),
    limit: z.number().int().min(1).max(10).default(5).describe('返回条数'),
  }),
  async execute(args, ctx) {
    const res = await fetch(`https://crm/orders/${args.orderId}`, { signal: ctx.signal });
    if (!res.ok) return { content: `HTTP ${res.status}`, isError: true };
    const order = await res.json();
    return {
      content: `订单 ${order.id}：状态=${order.status}`,
      data: order,
    };
  },
});
```

**Go**

```go
type lookupOrderArgs struct {
	OrderID string `json:"orderId" desc:"订单号，例如 A1001"`
	Limit   int    `json:"limit,omitempty" desc:"返回条数" min:"1" max:"10" default:"5"`
}

var LookupOrder = tool.Define(tool.Definition[lookupOrderArgs]{
	Name:        "lookup_order",
	Description: "按订单号查询订单。",
	SideEffect:  tool.SideEffectRead,
	Execute: func(ctx *tool.Context, args lookupOrderArgs) (tool.Result, error) {
		req, _ := http.NewRequestWithContext(ctx.Ctx, http.MethodGet,
			"https://crm/orders/"+url.PathEscape(args.OrderID), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return tool.Result{}, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return tool.Result{Content: fmt.Sprintf("HTTP %d", resp.StatusCode), IsError: true}, nil
		}
		var order Order
		if err := json.NewDecoder(resp.Body).Decode(&order); err != nil {
			return tool.Result{}, err
		}
		return tool.Result{
			Content: fmt.Sprintf("订单 %s：状态=%s", order.ID, order.Status),
			Data:    order,
		}, nil
	},
})
```

**映射规则**

| zod | struct tag |
|---|---|
| `z.string()` | `string` |
| `z.number().int()` | `int` / `int64` |
| `z.number()` | `float64` |
| `z.boolean()` | `bool` |
| `z.enum([...])` | `string` + `enum:"a,b,c"` |
| `.describe("...")` | `desc:"..."` |
| `.default(v)` | `default:"v"` + `omitempty` |
| `.min(n)` / `.max(n)` | `min:"n"` / `max:"n"` |
| `.regex(re)` | `pattern:"re"` |
| `.optional()` | `omitempty`（**必须加**） |
| `z.array(T)` | `[]T` |
| `z.record(...)` | `map[string]any` |

**关键差异**：Go 的 `z.optional()` 语义 = `omitempty`。
不加 `omitempty` 的字段会被视为 required，模型省略它会导致校验失败。

---

## 流程迁移

**TypeScript**

```ts
export const flow: FlowDefinition = {
  name: 'refund-review',
  entry: 'normalise',
  retry: { attempts: 2, baseDelayMs: 500 },
  nodes: [
    { id: 'normalise', kind: 'transform', fn: (prev) => normalise(prev), next: 'classify' },
    { id: 'classify', kind: 'agent', agent: 'triage', prompt: '分类：${input.message}', next: 'route' },
    {
      id: 'route', kind: 'branch',
      routes: [{ when: (prev) => prev.urgency === 'p0', to: 'escalate' }],
      else: 'draft',
    },
    { id: 'escalate', kind: 'transform', fn: () => ({ action: 'page' }) },
    { id: 'draft', kind: 'agent', agent: 'writer', prompt: '写回复' },
  ],
};
```

**Go**

```go
func RefundReviewFlow() *flow.Definition {
	normalise := flow.TransformNode("normalise", func(prev any, ctx *flow.Context) (any, error) {
		return Normalise(prev), nil
	})
	classify := flow.AgentNode("classify", "triage", "分类：${input.message}")
	route := flow.BranchNode("route", []flow.Route{{
		To: "escalate",
		When: func(prev any, ctx *flow.Context) bool {
			u, _ := eval.Dig(prev, "urgency")
			return u == "p0"
		},
	}}, "draft")
	escalate := flow.TransformNode("escalate", func(any, *flow.Context) (any, error) {
		return map[string]any{"action": "page"}, nil
	})
	draft := flow.AgentNode("draft", "writer", "写回复")

	nodes := []*flow.Node{normalise, classify, route, escalate, draft}
	normalise.Next = "classify"
	classify.Next = "route"
	// route 的分支由 routes/else 决定，不设 Next
	draft.Next = ""     // 结束

	return &flow.Definition{
		Name:  "refund-review",
		Entry: "normalise",
		Nodes: nodes,
		Retry: &core.RetryPolicy{Attempts: 2, Base: 500 * time.Millisecond},
	}
}
```

**节点对照**

| TS `kind` | Go 构造函数 | 差异 |
|---|---|---|
| `transform` | `flow.TransformNode(id, fn)` | fn 签名 `(prev any, ctx *Context) (any, error)` |
| `agent` | `flow.AgentNode(id, agentID, prompt)` | — |
| `tool` | `flow.ToolNode(id, toolName, args)` | — |
| `branch` | `flow.BranchNode(id, routes, elseTo)` | `Route{To, When}` |
| `parallel` | `flow.ParallelNode(id, mode, branches...)` | mode 是 string |
| `human-approval` | `flow.ApprovalNode(id, question, onDeny)` | — |
| `map` | `flow.MapNode(id, itemsFn, body, concurrency)` | itemsFn 返回 `[]any` |
| `loop` | `flow.LoopNode(id, maxIter, whileFn, body)` | — |
| `subflow` | `flow.SubflowNode(id, flowName, inputFn)` | — |

`next` 在 Go 里是结构体字段（`node.Next = "x"`）而不是构造函数参数。
`flow.Seq(a, b, c)` 可以批量补齐静态 Next（跳过 branch）。

---

## 配置迁移

**配置格式完全兼容**，但有两处 Go 版更严格：

### 1. 时长必须是字符串

```yaml
# TypeScript（毫秒数）
timeoutMs: 60000
budget:
  maxWallClockMs: 300000
retry:
  baseDelayMs: 400

# Go（时长字符串）
timeout: 60s
budget:
  maxWallClock: 5m
retry:
  base: 400ms
```

| TS | Go |
|---|---|
| `timeoutMs` | `timeout` |
| `baseDelayMs` | `base` |
| `maxDelayMs` | `max` |
| `maxWallClockMs` | `maxWallClock` |
| `policy.timeouts.<tool>` (数字) | `policy.timeouts.<tool>` (`"15s"`) |
| `providers.<x>.timeoutMs` | `providers.<x>.timeout` |

### 2. 未知字段一律报错

TS 版也是 `.strict()`，两者一致。但 Go 的 `DisallowUnknownFields` 更彻底：
连嵌套结构里的拼写错误也会报。

### 3. 字段名差异

| TS | Go |
|---|---|
| `agents[].policy.requireApproval` | 同 |
| `guardrails[].enabled` | 同（`*bool`，默认 true） |
| `memory.longTerm.enabled` | 同 |
| — | `providers[].maxRetries`（新增）|

其余字段名完全一致。

---

## HTTP API 迁移

**协议完全一致**：请求体、响应体、SSE 帧格式、错误码、HTTP 状态码都相同。
用 Go 版替换 TS 版时，客户端代码无需改动。

唯一注意：Go 版的 `Result.Structured` 是 JSON 形状（`map[string]any`），
TS 版也是（对象）。所以 `structured.result.category` 两边都能取值。

---

## 事件模型迁移

事件类型、字段名、顺序完全一致。差异：

| TS | Go |
|---|---|
| `ev.data.usage` 是普通对象 | `ev.Data["usage"]` 是 `model.Usage` 值 |
| `ev.turn` | `ev.Turn`（`-1` 表示无 turn）|
| `ev.type` 是 union 类型 | `ev.Type` 是 `core.EventType`（常量）|

`ev.Turn` 用 `-1` 而不是 `undefined` 表示「不属于某一轮」——
Go 没有 undefined，`0` 是合法的 turn 值，所以只能用哨兵值。
JSON 序列化时 `omitempty` 会省略负数以外的情况，但 `-1` 会被输出；
需要严格对齐时可自行过滤。

---

## 迁移检查清单

- [ ] 配置里所有 `*Ms` 换成时长字符串
- [ ] 每个工具的参数结构体补齐 `desc`/`enum`/`min`/`max`/`omitempty`
- [ ] 可选字段（原 `z.optional()`）加上 `omitempty`
- [ ] 流程节点改成 `flow.*Node` 构造函数 + 手动设 `Next`
- [ ] `parallel` 分支不再嵌套 `branch`（改用 subflow）
- [ ] 工具 `execute` 里透传 `ctx.Ctx` 给所有下游调用
- [ ] 自定义 provider 实现 `model.Provider`（`ID`/`Kind`/`Complete`）
- [ ] 自定义 guardrail 用 `guardrail.Base` 内嵌 + 实现 `Check`
- [ ] 自定义 store 实现 `memory.RunStore`（注意并发安全）
- [ ] `go test -race ./...` 全绿
- [ ] eval suite 迁到 Go，`--min-score` 门禁配置好
- [ ] 客户端无需改动（协议一致）——做一次回归确认

---

## 并存策略

两版可以同时跑：

```
           ┌──────────────┐
   请求 ──▶│ API Gateway  │
           └──┬────────┬──┘
              │        │
      /v1/runs   /preview
              ▼        ▼
        ┌─────────┐  ┌─────────┐
        │ Go 版   │  │ TS 版   │
        │ (生产)  │  │ (原型)  │
        └────┬────┘  └────┬────┘
             │            │
        .agent-loop/   .agent-loop-ts/
```

追踪文件格式一致，可以用同一套 jq 脚本分析两边。
配置文件的公共部分可以共享，用 `extends` 分环境加载。
