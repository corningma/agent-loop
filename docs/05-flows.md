# 05 · 流程编排

单个 agent 擅长「一步决策」。真实业务流程往往多步骤、有分支、需要并发和人工审核。
`flow.Executor` 把 agent 当积木，用**声明式节点图**编排。

---

## 什么时候该用流程

| 场景 | agent 工具循环 | 流程 |
|---|---|---|
| 单次分类/抽取/改写 | ✅ | 过度设计 |
| 2–3 步且路径固定 | 可以 | ✅ 更可控 |
| 有明确分支条件 | ✗ 模型可能不按预期路由 | ✅ |
| 需要人工审批 | 只能整段审批 | ✅ 精确到节点 |
| 批处理（逐条处理列表） | ✗ | ✅ `MapNode` |
| 需要确定性步骤（不花 token） | ✗ | ✅ `TransformNode` |
| 多个独立子任务并行 | ✗ 串行且慢 | ✅ `ParallelNode` |

判断标准：**路径是否确定**。确定交给流程，不确定交给模型。

---

## 最小流程

```go
def := &flow.Definition{
	Name:  "echo",
	Entry: "start",
	Nodes: []*flow.Node{
		flow.TransformNode("start", func(prev any, ctx *flow.Context) (any, error) {
			input, _ := prev.(map[string]any)
			text, _ := input["text"].(string)
			return map[string]any{"upper": strings.ToUpper(text)}, nil
		}),
	},
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Flows: []*flow.Definition{def}})
res, _ := loop.RunFlow(context.Background(), "echo", map[string]any{"text": "hello"}, runtime.FlowOptions{})
// res.Result == map[string]any{"upper": "HELLO"}
```

---

## 核心概念

### 输出与 Outputs

每个节点执行完，返回值存进 `ctx.Outputs[node.ID]`。后续节点用模板引用：

```go
flow.AgentNode("draft", "writer", "根据 ${outputs.classify.result.category} 写回复")
```

可引用 `${input.x}`、`${outputs.<nodeId>.<path>}`、`${state.<key>}`、
`${item}`（map 内）、`${index}`、`${prev}`。

**引用了不存在的路径会直接失败**（`FLOW_NODE_FAILED` + 缺失路径列表），
不会静默变成空字符串——这避免 prompt 静默漂移。

### 控制转移

三种方式：

```go
// 1. 静态 Next（最常见）
flow.TransformNode("a", fn).Next = "b"

// 2. NextFunc（根据输出决定）
node.NextFunc = func(output any, ctx *flow.Context) string {
	if ok, _ := output.(bool); ok { return "success" }
	return "retry"
}

// 3. BranchNode（多路分支，不能有 Next）
flow.BranchNode("route", []flow.Route{{To: "a", When: cond}}, "fallback")
```

**没有任何后继 = 流程结束**。最后一个执行的节点产出即 `Result`。

`flow.Seq(a, b, c)` 是糖：按顺序补齐静态 `Next`（跳过分支节点）。

### 第一个节点收到的 prev

流程输入本身。所以起步常见：

```go
flow.TransformNode("normalise", func(prev any, ctx *flow.Context) (any, error) {
	input, _ := prev.(map[string]any)   // 这就是 RunFlow 的 input
	// ...
})
```

---

## 节点全解

### `TransformNode` — 纯函数

```go
flow.TransformNode("decide", func(prev any, ctx *flow.Context) (any, error) {
	limit, _ := ctx.Config["autoApproveUnderUsd"].(float64)
	amount, _ := eval.Dig(prev, "result.amountUsd")
	return amount.(float64) <= limit, nil
})
```

- 可以返回 error（触发节点重试）。
- 适合：归一化、业务规则、拼装下游参数、验证数据。
- **不花 token，也不要放 LLM 判断**。

### `AgentNode` — 调用 agent

```go
node := flow.AgentNode("classify", "triage", "分类这个工单：${input.message}")
node.Timeout = int64(45 * time.Second)
```

- prompt 支持模板。
- 节点输出是 `result.Structured`（若模型调了 `finish`），否则 `result.Output`。
  **强烈建议让 agent 用 finish 输出 JSON**，流程里就能直接访问字段。
- agent run 失败（status != completed）会触发节点重试。

### `ToolNode` — 直接调工具（不花 token）

```go
flow.ToolNode("record", "state_set", map[string]any{
	"key":   "outcome",
	"value": "${outputs.draft}",
})
```

参数模板会先渲染再校验。用于确定性副作用：写库、发通知、落盘。

### `BranchNode` — 多路分支

```go
flow.BranchNode("route", []flow.Route{
	{
		To: "escalate",
		When: func(prev any, ctx *flow.Context) bool {
			u, _ := eval.Dig(prev, "result.urgency")
			return u == "p0" || u == "p1"
		},
	},
	{
		To: "clarify",
		When: func(prev any, ctx *flow.Context) bool {
			needs, _ := eval.Dig(prev, "result.needsClarification")
			return needs == true
		},
	},
}, "gather")   // else
```

按顺序求值，第一个 `true` 胜出；都不匹配走最后的 `else`（必填）。

### `ParallelNode` — 并发

```go
flow.ParallelNode("gather", "all",   // "all" 默认；"any" 表示至少一个成功即可
	flow.AgentNode("order", "researcher", "查订单 ${input.orderId}"),
	flow.AgentNode("policy", "researcher", "查政策 ${outputs.classify.result.category}"),
)
```

- 每个分支的输出存到 `ctx.Outputs[branch.ID]`（不是 `outputs[parallel.ID]`）。
- 节点自身输出是 `{branchID: output}` 的对象。
- 分支内不能嵌套 `branch`/`parallel`（用 `SubflowNode` 替代）。
- **共享 `ctx.State`**：并发写同一 key 有竞争，各分支请用不同 key。
- `"any"` 适合「尽力而为」的上下文收集。

### `ApprovalNode` — 人工审批

```go
node := flow.ApprovalNode("review", "确认发送这封邮件？", "rejected")
```

需要提供审批人：

```go
res, _ := loop.RunFlow(ctx, "send-mail", input, runtime.FlowOptions{
	Approver: func(ctx context.Context, question string) (bool, error) {
		return askOperatorInSlack(ctx, question)   // 你的实现
	},
})
```

审批人缺失时节点直接失败（不会静默放行）。拒绝时若有 `OnDeny` 则路由过去，
否则流程失败。

### `MapNode` — 遍历数组

```go
flow.MapNode("classifyEach",
	func(ctx *flow.Context) []any { return ctx.Input["tickets"].([]any) },
	flow.AgentNode("one", "triage", "分类：${item}"),
	3,   // concurrency
)
```

- body 内可用 `${item}` 和 `${index}`。
- 输出是结果数组（顺序与输入一致）。
- 单条失败会让整个 map 节点失败（用节点 `Retry` 缓解）。
- 每个 item 拿到一份 `State` 拷贝（`__item`/`__index`/`__prev`），互不污染。

### `LoopNode` — 条件循环

```go
flow.LoopNode("iterate", 5,                     // maxIterations 必填
	func(last any, ctx *flow.Context) bool {     // 返回 true 继续
		needMore, _ := eval.Dig(last, "needsMore")
		return needMore == true
	},
	flow.AgentNode("step", "researcher", "继续查：${prev}"),
)
```

body 收到的 `prev` 是上一次迭代结果（首次是循环节点自身的 prev）。

### `SubflowNode` — 子流程

```go
flow.SubflowNode("review", "refund-review", func(ctx *flow.Context) map[string]any {
	return map[string]any{
		"orderId": ctx.Outputs["normalise"].(map[string]any)["orderId"],
		"amount":  ctx.Outputs["classify"].(map[string]any)["amount"],
	}
})
```

用于复用流程、绕过 parallel 不能嵌套的限制、或模块化。
子流程共享父流程的 `State`，但有自己的 `Outputs` 命名空间。

---

## 节点级容错

```go
node := flow.AgentNode("flaky", "researcher", "...")
node.Retry = &core.RetryPolicy{Attempts: 3, Base: 500 * time.Millisecond}
node.Timeout = int64(30 * time.Second)
node.OnErrorNext = "degraded"     // 失败后去哪（而不是让流程失败）
```

失败时：

- `ctx.Outputs[id] = {"error": {"code": ..., "message": ...}}`
- `ctx.State["__error_" + id] = {"code": ..., "message": ...}`

下游可以据此降级：

```go
flow.TransformNode("degraded", func(_ any, ctx *flow.Context) (any, error) {
	return map[string]any{
		"reply":  "系统繁忙，已转人工",
		"reason": ctx.State["__error_gather"],
	}, nil
})
```

流程级 `Retry` 是所有节点的默认值。

---

## 模板参考

| 表达式 | 含义 |
|---|---|
| `${input.orderId}` | 流程输入字段 |
| `${outputs.classify.result.category}` | 某节点输出的深路径 |
| `${outputs.items.0.id}` | 数组下标（数字段） |
| `${state.outcome}` | 共享状态 |
| `${item}` / `${index}` | map/loop 当前元素/索引 |
| `${prev}` | 上一个节点的输出 |

渲染一个对象/数组时会递归处理每个字符串值：

```go
flow.ToolNode("send", "http_request", map[string]any{
	"url":  "https://notify.internal/api",
	"body": map[string]any{"text": "${outputs.draft}"},   // 递归渲染
})
```

想让某个值保持对象而不是字符串，用闭包：

```go
{
	ID:   "record",
	Kind: flow.KindTransform,
	Run: func(ctx *flow.Context) (any, error) {
		ctx.State["outcome"] = ctx.Outputs["draft"]   // 保持对象
		return ctx.Outputs["draft"], nil
	},
}
```

---

## 完整示例

`cmd/agent-loop/examples.go` 里的 `SupportTriageFlow()` 是可直接跑的参考：

```
normalise(transform)     归一化输入
   ↓
classify(agent)          LLM 分类，输出结构化 JSON
   ↓
route(branch)            ── p0/p1 ──▶ escalate(transform) ──┐
   │                     ── 需澄清 ──▶ clarify(agent) ──────┤
   │                     ── 其他 ────▶ gather(parallel) ─────┤
   │                                    ├─ orderLookup      │
   │                                    └─ policyLookup     │
   │                                        ↓              │
   │                                   draft(agent)         │
   ↓                                        ↓              │
   └──────────────────────────────────▶ review(approval)
                                            ↓ 通过
                                       record(tool)  →  done
                                            ↓ 拒绝
                                       rejected(transform)
```

运行：

```bash
go run ./cmd/agent-loop flow --flow support-triage \
  --config examples/trip-flow/config/trip-planner.mock.yaml \
  --input '{"message":"订单 A1001 到货破损","orderId":"A1001"}'
```

---

## 校验规则

`flow.Validate` 在注册时执行，捕获：

- 重复节点 id
- `Entry` 指向不存在的节点
- `Next` / `OnErrorNext` / `OnDeny` / route 目标 / 分支 Next 指向不存在的节点
- `BranchNode` 同时配了 `Next`（语义冲突）
- `ParallelNode` 无分支，或分支里嵌套 `branch`/`parallel`，或 `Mode` 非法
- `MapNode` 无 body 或 body 是 branch
- `LoopNode` 无 body 或无 `MaxIterations`
- `ApprovalNode` 无 question
- `SubflowNode` 无 flow 名
- 无 `Run` 函数的节点

错误在 `FlowRegistry.Register` 阶段抛出（`FLOW_INVALID`），不会等到运行时。

---

## 观测

节点级事件：

```
flow.node.start   { flow, node, kind, visit }
flow.node.finish  { flow, node, status, durationMs, visits }
flow.edge         { flow, from, to }
flow.branch       { flow, node, to }
approval.requested / approval.resolved
```

`RunResult.Trace` 是节点级执行记录：

```json
[
  {"nodeId":"normalise","kind":"transform","status":"ok","durationMs":0,"visits":1},
  {"nodeId":"classify","kind":"agent","status":"ok","durationMs":1203,"visits":1},
  {"nodeId":"route","kind":"branch","status":"ok","durationMs":0,"visits":1}
]
```

`visits` 记录进入次数——排查循环问题很有用。

---

## 断点续跑

`RunInput.Resume` 支持从指定节点恢复：

```go
exec := flow.NewExecutor(registry)
res, _ := exec.Run(fctx, "my-flow", flow.RunInput{
	RunID: "flowrun_x",
	Input: input,
	Resume: &flow.ResumeState{
		NodeID:  "draft",
		Visits:  map[string]int{"normalise": 1, "classify": 1},
		Outputs: savedOutputs,
	},
})
```

设计上每个节点都应当是幂等的（重跑一次不产生额外副作用），
所以「回退一个节点重跑」是安全的恢复策略。

`runtime.Loop.RunFlow` 的 `OnNodeComplete` 会在每个节点后写快照（含 cursor），
配合 `ResumeState` 即可实现持久化续跑。

---

## 实践建议

**1. 先画图再写代码**
把业务画成节点图，标注哪些是判断、哪些是副作用。图清楚了代码就是直译。

**2. TransformNode 尽量多**
能用确定性代码做的，绝不要交给 LLM。归一化、格式转换、阈值判断、拼装参数
都应该是 transform。

**3. agent 节点只做一件事**
一个 agent 节点 = 一次 LLM 决策。不要塞「分类+抽取+写回复」，拆成三个节点：
可观测、可单独重试、prompt 更好写。

**4. 副作用放最后**
「查数据 → 生成内容 → 人审 → 写库」顺序天然正确。
写操作放前面，后面失败就要处理补偿。

**5. 每个节点都要有超时**
默认 120s。LLM 节点建议 30–60s；工具节点按接口 SLA 设。

**6. 用 OnErrorNext 而不是让流程崩溃**
面向用户的服务，降级回复（"已转人工"）比 500 好。

**7. 分支条件写纯函数**
`When` 里只读 `prev` 和 `ctx`，不要发请求、不要改状态——
否则重试会导致重复副作用。
