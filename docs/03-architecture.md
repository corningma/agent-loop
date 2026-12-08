# 03 · 架构

## 分层

```
接入层   cmd/agent-loop        server/            (你的业务代码)
          flags/输出            HTTP + SSE          直接 import runtime
                 │                  │
                 └────────┬─────────┘
                          ▼
门面    runtime.Loop
        Run / RunFlow / Resume / Check / Remember
                          │
        ┌─────────────────┴─────────────────┐
        ▼                                   ▼
执行    runner.Runner                     flow.Executor
        单 agent 工具循环                  节点图遍历
        budget → compact → model           branch/parallel/map/loop
        → policy → guardrail → tool        subflow/approval
        │                                   │
        └───────────────┬───────────────────┘
                        ▼
领域    model/    memory/    tool/    guardrail/
横切    core/errors  core/events  core/retry  core/logger  config/
                        │
                        ▼
适配    model/providers/{openai,anthropic,mock}
        memory/store  runtime/tracer
```

依赖方向严格单向。两处刻意的解耦：

- `runner` **不 import `guardrail`**，而是自己声明 `GuardrailRunner` 接口，
  由 `runtime` 用 `pipelineAdapter` 桥接。这样 runner 能脱离防护层单独测试。
- `flow` **不 import `tool`**，而是通过 `Context.CallTool` 函数注入。
  流程只关心「调用一个工具并拿到结果」，不关心工具怎么注册。

---

## 一次 `loop.Run()` 的完整链路

```
loop.Run(ctx, "support", input)
  │
  ├─ 找 agent 配置，否则返回 CONFIG_INVALID
  ├─ NewEventBus(runId) + 挂载 tracer / listeners / logger
  ├─ 为本次 run 构造独立的 guardrail pipeline（agent 的作用域在前）
  ├─ config.ResolveBudget/Retry/Policy（默认值 < global < agent）
  │
  └─ runner.New(...).Run(ctx, runId, input)
        │
        ├─ emit(run.start)
        ├─ [try]
        │   ├─ guardrail(input)  ── block → GUARDRAIL_BLOCKED
        │   │                       redact → 替换文本后继续
        │   ├─ conversation.AddUser(cleaned)
        │   └─ for (;;)                                  ← 主循环
        │       ├─ budget.ThrowIfExceeded()               六维度
        │       ├─ budget.NewlyNearLimit() → budget.warning
        │       ├─ turn++; budget.AddTurn()
        │       ├─ conversation.MaybeCompact()            超阈值分段丢弃
        │       ├─ emit(model.request)
        │       ├─ router.Complete(...)                   ← 见下
        │       ├─ conversation.RecordUsage(usage, cost)
        │       ├─ conversation.AddAssistant(text, toolCalls)
        │       ├─ if len(toolCalls) == 0 → break         ← 模型认为结束
        │       └─ for each toolCall
        │           ├─ budget.ThrowIfExceeded(); AddToolCall()
        │           ├─ EvaluatePolicy()                   deny/allow/approval
        │           ├─ RepeatDetector.Observe()           同参重复>3 → 拒绝
        │           ├─ guardrail(preTool, argsJSON)
        │           ├─ WithTimeout(tool.Execute(...))     参数校验 → 执行
        │           ├─ guardrail(postTool, output)        只能 redact
        │           ├─ conversation.AddToolResult(...)
        │           └─ if result.StopRun → break 主循环
        │
        ├─ guardrail(output) → result.Output               仅成功路径
        ├─ [catch] → status = failed | cancelled，保留已有消息与用量
        ├─ emit(run.finish / run.error)
        └─ store.Save(snapshot)
```

关键点：

1. **input 防护在 try 内部**。被拦截返回 `status: failed` 的 Result，
   而不是抛异常——调用方只需处理一种形态。
2. **工具失败不终止 run**。异常转成 `IsError: true` 的工具结果喂回模型，
   模型通常能自我纠正。
3. **`StopRun` 是唯一中断信号**（`finish` 工具用它）。它跳出循环但保留正常收尾。
4. **每轮只调一次模型**。多个 tool_calls 在同一轮内全部执行完再进入下一轮，
   符合 OpenAI/Anthropic 的工具调用协议。
5. **output 防护只在成功路径跑**。失败的 run 没有值得检查的答复。

---

## 模型调用链

```
runner.Runner
  └─ model.Router.Complete(req, RouteOptions)
       │
       ├─ models.Chain(modelID, 4)          主模型 + fallback（去重、防环）
       │
       └─ for (m := range chain)
           ├─ providers.Get(m.Provider)
           │
           └─ core.WithRetry(attempt => provider.Complete(...))
                 │
                 ├─ 成功 → model.CostUSD(m, usage) → OnResponse hook
                 │        → return RouteResult{Response, ModelID, CostUSD, Attempts}
                 │
                 └─ 失败 → retryable? 指数退避重试同一模型
                           非 retryable 或耗尽 → OnFallback → 下一个模型
                                                 → 链结束 → PROVIDER_ERROR
```

所有用量与计费都集中在 `model.Router`，`runner` 只记账。
新增 provider 自动获得重试/降级/成本能力。

---

## 流程与 agent 的关系

流程不直接持有模型，而是通过函数注入复用 `loop.Run`：

```
flow.Executor.Run("refund-review")
  └─ node: agent → ctx.CallAgent(agentID, renderedPrompt)
                     └─ runtime.Loop.Run(agentID, ...)   ← 独立 runId、独立预算检查
                                                          （费用汇总回流程）
```

带来：

- 流程里每个 agent 步骤都是完整可观测的 run（有自己的 trace）；
- 节点级 `retry` 重跑整个 agent run；
- 流程没有独立的预算对象，成本按子 run 累加后由调用方汇总。

---

## 数据契约

### runner.Result

```go
type Result struct {
    RunID      string           `json:"runId"`
    AgentID    string           `json:"agentId"`
    Status     string           `json:"status"`     // completed | failed | cancelled
    Output     string           `json:"output"`     // 最终自然语言
    Structured any              `json:"structured"` // finish 的结构化结果（JSON 形状）
    Turns      int              `json:"turns"`
    Usage      model.Usage      `json:"usage"`
    CostUSD    float64          `json:"costUsd"`
    DurationMs int64            `json:"durationMs"`
    ToolCalls  []ToolCallRecord `json:"toolCalls"`  // 有序、含参数/结果/耗时/是否被拒
    Messages   []model.Message  `json:"messages"`   // 完整历史，可回放
    Error      *ResultError     `json:"error,omitempty"`
    Meta       map[string]any   `json:"meta,omitempty"`
}
```

### flow.RunResult

```go
type RunResult struct {
    RunID      string         `json:"runId"`
    Flow       string         `json:"flow"`
    Status     string         `json:"status"`
    Outputs    map[string]any `json:"outputs"`    // 每个节点的产出
    Trace      []TraceEntry   `json:"trace"`
    Result     any            `json:"result"`     // 最后一个成功节点的产出
    DurationMs int64          `json:"durationMs"`
    Error      *RunError      `json:"error,omitempty"`
}
```

### core.Event

```go
type Event struct {
    Seq   int            `json:"seq"`      // run 内单调递增
    Type  EventType      `json:"type"`
    At    string         `json:"at"`
    RunID string         `json:"runId"`
    Turn  int            `json:"turn,omitempty"`
    Data  map[string]any `json:"data"`
}
```

---

## 扩展点

| 想改什么 | 实现 | 注册方式 |
|---|---|---|
| 新模型供应商 | `model.Provider`（`ID`/`Kind`/`Complete`） | `ProviderRegistry.Register(kind, factory)` |
| 新工具 | `tool.Define[tool.Definition[T]]` | `runtime.BuildOptions.Tools` |
| 新防护规则 | `guardrail.Guardrail`（`ID`/`Stage`/`Action`/`Check`） | `BuildOptions.Guardrails` 或 `builtin.Factories` |
| 新存储 | `memory.RunStore` / `memory.LongTermStore` | `BuildOptions.Store` / `LongTerm` |
| 新流程节点 | 加 `flow.Kind` + `executor.runNode` 分支 | 直接改 `flow` 包 |
| 人审交互 | `runner.ApprovalFunc` | `BuildOptions.Approvals` |
| 流式输出 | `model.Streamer` | 由 provider 实现 |

详见 [11-extending.md](11-extending.md)。

---

## 设计取舍

**为什么不用 LangChain / Vercel AI SDK？**
它们解决「快速拼装」，不解决「生产上跑得住」。本项目刻意只保留必要抽象，
把工程约束（预算、权限、防护、可观测、评测）做成内建能力。代价是要自己写工具适配，
收益是每个行为都可预测、可断言、可回放——86 个测试就是证明。

**为什么工具参数用反射 + 结构体 tag，而不是手写 JSON Schema？**
一次定义同时得到两样东西：给模型看的 JSON Schema、运行时校验规则。
两者不可能不一致，因为来自同一个 tag 集合。

**为什么上下文压缩按「段」而不是按「消息」？**
工具调用协议要求 `assistant(tool_calls)` 和后续 `tool` 结果必须成对。
按消息裁剪必然产生孤儿消息，下一次请求直接被 provider 拒。
按段（user 开头，含其后的 assistant 与 tool）是唯一安全的粒度。
`memory_test.go` 里有一条专门断言这个。

**为什么被拒绝的工具调用要喂回模型？**
拒绝是信息。模型知道「这个工具不能用」后会换路；如果直接抛错终止，用户看到失败，
而实际上换个方法就能完成。这符合「错误是反馈」的 agent 设计原则。

**为什么 `flow.Node` 是结构体而不是 interface？**
9 种节点 × 一个 interface 实现 + 构造函数 = 大量样板。
用结构体承载公共字段（ID/Next/Retry/OnErrorNext…），`Kind` 决定语义，
`Run` 承担差异。校验器按 `Kind` 分支，可读性几乎无损，代码量减半。

**为什么事件总线是同步派发？**
一个 run 只有一个真理来源。同步派发保证 SSE 帧序与 JSONL 行序严格一致，
不会因为 goroutine 调度出现乱序或丢帧（这是 TS 版 `Promise` 语义下踩过的坑——
Go 版第一版我用了 goroutine 消费，SSE 只吐出了 `result` 一帧，测试立刻抓到）。
代价是 listener 必须快；重活请自己开 goroutine 或写队列。

**为什么并发用 goroutine 但 run 内串行？**
单 run 内串行让预算和事件顺序可预测；跨 run 完全并行（`loop.Run` 无共享可变状态）。
`parallel`/`map` 节点内部真并发，用 `sync.WaitGroup` + worker 池。

---

## 并发模型

- **单 run 内串行**：一轮一个模型调用，工具按顺序执行（除 `parallel`/`map` 节点）。
- **跨 run 并行**：`loop.Run` 之间完全独立，直接 `go` 起来即可。
  共享的 `ToolRegistry`/`Router` 是只读的（内部有 RWMutex 保护注册操作）。
- **流程内并行**：`parallel` 用 `WaitGroup` + 每分支 goroutine；`map` 用 worker 池。
  分支共享 `ctx.State`，并发写同一 key 有竞争——用不同 key。
- **背压**：HTTP 层每个请求一个 run，没有全局队列。限流在网关层做。

`-race` 全绿是硬要求，CI 必须跑。

---

## 错误处理策略

| 场景 | 处理 |
|---|---|
| 模型限流 / 5xx / 超时 | 重试 → 降级 → `PROVIDER_ERROR` |
| 模型参数非法（400） | 不重试，降级 |
| 工具参数不合约束 | 不抛错，把校验错误喂回模型 |
| 工具执行返回 error | 转 `IsError` 结果喂回模型 |
| 工具被策略拒绝 | 转提示文本喂回模型 |
| 输入被 guardrail 拦截 | run `failed`，`GUARDRAIL_BLOCKED` |
| 预算超限 | run `failed`，`BUDGET_EXCEEDED`，保留已完成工作 |
| 流程节点失败 | 有 `OnErrorNext` 则路由；否则 `FLOW_NODE_FAILED` |
| 调用方取消 | run `cancelled`，不重试 |
| guardrail panic | 视为 block（fail closed） |
