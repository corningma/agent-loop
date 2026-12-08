# agent-loop on Temporal

Durable execution for agent-loop flows. **Opt-in子模块**：核心 `agent-loop` 依旧零第三方依赖，本模块单独 `go.mod`。

```bash
cd temporal && go test ./...     # 不需要 Temporal Server，testsuite 自带 replay 引擎
```

## 为什么整个 flow 是一个 Activity

把每个 flow 节点映射成 Temporal workflow step 是**做不到**的，因为节点逻辑都是 Go 闭包：

```go
Node.Run      func(ctx *Context) (any, error)   // transform 业务逻辑
Node.When     func(ctx *Context) bool           // 分支条件
Node.NextFunc func(output any, ctx *Context) string
Node.While    func(last any, ctx *Context) bool
Node.Items    func(ctx *Context) []any
```

Temporal 要求 **deterministic replay**：它按事件历史重放 workflow 函数，必须得到同样的决策。闭包对事件历史是不透明的 —— 几小时后在另一个进程重放，分支可能走向不同路径。所以「把 flow.Executor 换成 Temporal」在现有模型下不成立。

本模块的取舍：**Temporal 负责"这次运行"的持久化/重试/调度/可观测，flow 在一个 Activity 里整体执行。**

得到什么：

- **崩溃安全**：worker 挂了，Temporal 重新派发 Activity
- **可恢复**：flow 每节点 checkpoint 一个 Cursor，重新派发时从最后完成的节点继续，不从头再来（`FlowOptions.Resume`）
- **长任务**：`HeartbeatTimeout` + 每节点心跳，4 小时的生成循环也活着
- **可观测**：flow 事件转成 heartbeat detail，可 Query

得不到什么（别期待）：

- Temporal UI 时间线里**没有**逐节点条目（一次运行 = 一个 span）
- Temporal 层面的**逐节点**重试策略（flow 自己的 Retry 先生效）
- Temporal 决定分支走向（决策留在 Activity 里）

> 要真正的逐节点 Temporal step，需要把 flow 模型改成**声明式节点**（用表达式替代闭包），让分支条件可重放。那是 flow 模型改造，不是集成改造。

## 接入

### 1. 起 Temporal

```bash
# 本地开发
temporal server start-dev
# 或
docker run --rm -p 7233:7233 temporalio/auto-setup:latest
```

### 2. 起 worker

```bash
cd temporal
go run ./cmd/worker -config ../examples/trip-flow/config/trip-planner.mock.yaml -address localhost:7233
```

`-config` 只需指向任何一个**声明式 pipeline** 的 YAML（trip-flow 的 mock 配置就可用）。
worker 还需在 `runtime.BuildOptions.Flows` 里显式注册要跑的 flow，否则启不起来：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
    Config: cfg,
    Flows:  []*flow.Definition{BuildTFGenFlow("tf-gen", req)},
})
acts := &temporal.Activities{Loop: loop}
temporal.RegisterWorker(w, acts)
```

### 3. 触发

```go
c, _ := client.Dial(client.Options{HostPort: "localhost:7233"})
run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
    ID:        "tfgen-cfw-1",
    TaskQueue: temporal.TaskQueue,
}, temporal.FlowWorkflow, temporal.Inputs{
    Flow:  "tf-gen",
    Input: map[string]any{"service": "cfw", "resource": "nat_fw_switch"},
})
var out temporal.Outputs
err = run.Get(ctx, &out)
```

`RunID` 留空时用 workflow ID —— 所以同一 workflow ID 的重试会 resume 同一个 checkpoint，而不是开新 run。

## 关键实现细节（都踩过）

**① Activity 名字必须显式注册。**
SDK 默认用方法名 `RunFlow` 注册。workflow 里调度的是常量 `AgentLoop.RunFlow`，两者不一致会得到
`unable to find activityType=AgentLoop.RunFlow`：

```go
w.RegisterActivityWithOptions(acts.RunFlow, activity.RegisterOptions{
    Name: ActivityRunFlow,
})
```

**② `RecordHeartbeat` 在非 Activity 上下文会 panic。**
单元测试、进程内直接调用都没有 Activity 信息。必须 gate + recover，否则心跳 goroutine 会把整个进程带崩：

```go
if activity.IsActivity(ctx) {
    go heartbeatForever(ctx, ...)
}
// 且每次 RecordHeartbeat 都 defer recover()
```

**③ 人工审批不能阻塞 worker。**
Temporal 没有「Activity 内等 signal」的原语。默认实现直接 deny 并给出可执行提示，而不是占住一个 worker slot 直到超时：

```go
Approver: func(ctx, question) (bool, error) {
    return false, core.NewError(core.CodeToolDenied, "no approval channel configured")
}
```

生产环境把 `Activities.Approver` 接到真实渠道（Slack / 工单 / 一个 signals 子 workflow）。

## 测试

`testsuite` 提供真实的 replay 引擎，不需要 Server：

| 用例 | 断言 |
|---|---|
| `TestFlowWorkflowRunsFlowEndToEnd` | workflow → activity → flow → 结果能回来 |
| `TestFlowWorkflowRejectsEmptyFlowName` | 空 flow 名快速失败 |
| `TestActivityWithoutLoopFailsLoudly` | 装配错误不会静默"成功" |
| `TestActivityPropagatesFlowFailure` | flow 失败经 Outputs 带分类错误码 |
| `TestApproverDeniesByDefault` | 未配置审批必须是 deny，不是 allow |
| `TestApproverUsesConfiguredCallback` | 配置了就走配置（不包装、不翻转） |
| `TestRunIDDefaultsToWorkflowID` | 同 workflow ID 重试走同一 checkpoint |

## 与「不用 Temporal」的对比

`Loop.RunFlow` 本身已经支持 checkpoint + resume（`FlowOptions.Resume` + `Cursor.Next`）。
Temporal 加的是**调度与运维**：多机 worker、指数退避、超时、运行历史、UI 查询、cron。

只用单机、能接受进程重启就丢一次运行 → 不需要 Temporal，直接 `RunFlow`。
