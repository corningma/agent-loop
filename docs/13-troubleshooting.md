# 13 · 排障

按错误码查。

---

## 快速定位

| 症状 | 最可能原因 | 小节 |
|---|---|---|
| `CONFIG_INVALID` | 字段拼错 / 引用不存在 | §1 |
| `PROVIDER_ERROR`（401/403） | 密钥错误或未注入 | §2 |
| `PROVIDER_RATE_LIMIT` | 撞限流 | §3 |
| `PROVIDER_TIMEOUT` | 模型慢 / 超时太短 | §3 |
| run 提前结束、`Output` 为空 | 模型没输出内容就停了 | §4 |
| 模型不调用工具 | 工具描述/schema 有问题 | §5 |
| `TOOL_ARGS_INVALID` 反复 | schema 描述不清 | §5 |
| `TOOL_DENIED` | 策略/路径限制 | §6 |
| `BUDGET_EXCEEDED` | 轮次/成本/时间超限 | §7 |
| `GUARDRAIL_BLOCKED` | 误伤或真拦截 | §8 |
| `FLOW_NODE_FAILED` | 节点失败 | §9 |
| `FLOW_INVALID` | 流程定义错误 | §9 |
| `CHECKPOINT_INVALID` | 快照不存在/损坏 | §10 |
| 输出被截断 | `maxOutputTokens` 太小 | §11 |
| 成本异常高 | 上下文膨胀 / 死循环 | §12 |
| `DATA RACE` | 并发写共享状态 | §13 |
| 中文乱码 | 编码问题 | §14 |

---

## §1 CONFIG_INVALID

```
error [CONFIG_INVALID]: invalid configuration:
  - model "fast" references unknown provider "opnai" (known: openai, qwen)
  - agent "triage" references unknown model "fsat"
```

所有问题一次性列出，带精确路径。

| 报错 | 修复 |
|---|---|
| `unknown field "xxx"` | 字段名拼错或不存在。对照 [02-configuration.md](02-configuration.md) |
| `references unknown provider` | `models[].provider` 写错 |
| `fallback "x" is not defined` | `models[].fallback` 指向不存在的 model |
| `defaults.model "x" is not defined` | `defaults.model` 必须存在于 `models` |
| `agent "x" references unknown model` | agent 的 model 名拼错 |
| `systemPromptFile not found` | 相对路径是**相对配置文件目录**，不是 cwd |
| `postTool stage cannot use action=block` | postTool 只能 redact/warn |
| `missing environment variable "X"` | `${X}` 插值但未设置；用 `${X:-默认值}` |
| `expected time.Duration, received string` | 旧版本用 `timeout: 60`（数字），新版要 `timeout: 60s` |
| `unknown field in JSON body` | 请求体字段名错 |

```bash
go run ./cmd/agent-loop validate --config agent-loop.yaml
```

---

## §2 PROVIDER_ERROR (401/403)

```
error [PROVIDER_ERROR]: openai auth failed (401): Incorrect API key provided
```

按顺序检查：

1. **环境变量是否真的存在**

```bash
echo "${OPENAI_API_KEY:0:8}... len=${#OPENAI_API_KEY}"
```

2. **`apiKeyEnv` 名字是否正确**

```yaml
providers:
  openai:
    apiKeyEnv: OPENAI_API_KEY     # 必须是环境变量的真实名字
```

3. **密钥是否被污染**（复制时带空格/引号/换行）

```bash
printf '%s' "$OPENAI_API_KEY" | xxd | head -2
```

4. **`baseUrl` 是否匹配密钥颁发方**：用 OpenAI 的 key 打 Azure 的 endpoint 必然 401。

5. **内部网关是否要额外 header**

```yaml
providers:
  gw:
    kind: openai
    headers:
      x-api-key: ${GW_KEY}          # 有些网关不用 Bearer
      x-tenant: acme
```

6. **配置里的 `apiKey` 是否覆盖了 `apiKeyEnv`**：`apiKey` 优先级更高，
   写了旧值会一直用旧的。

---

## §3 限流与超时

### PROVIDER_RATE_LIMIT

框架已自动重试（默认 3 次指数退避）。仍失败时：

```yaml
retry:
  attempts: 5
  base: 1s
  max: 30s
  jitter: 0.3

models:
  - id: fast
    model: gpt-4o-mini
    provider: openai
    fallback: [backup]        # 换 provider 兜底
```

治本：降低并发、升级配额、多 provider 分流。

### PROVIDER_TIMEOUT

```
error [PROVIDER_TIMEOUT]: openai request timed out after 2m0s
```

```yaml
providers:
  openai:
    timeout: 180s     # 长 prompt / 大模型需要更长
```

也要检查 `budget.maxWallClock` 是否比 provider timeout 还小——那样永远先撞预算。

---

## §4 run 提前结束 / 输出为空

```bash
cat .agent-loop/traces/<runId>.jsonl \
  | jq -r 'select(.type=="model.response") | {finishReason: .data.finishReason, len: .data.contentLength}'
```

| `finishReason` | 含义 | 修复 |
|---|---|---|
| `stop` 且 `len: 0` | 模型主动不说话了 | 见下 |
| `length` | 被 `maxOutputTokens` 截断 | 调大 |
| `tool_calls` | 要调工具但循环结束了 | 检查 `budget.maxTurns` |
| `content_filter` | 被 provider 审核拦截 | 改 prompt 或换 provider |

`stop` + 空输出的常见原因：

1. **system prompt 要求它调工具但工具不可用** → 提示模型「工具不可用时直接回答」。
2. **模型认为任务已完成但没输出文字**（调完 `finish` 后）→ 正常，看 `Structured`。
3. **prompt 有矛盾指令**（"只输出 JSON" + "用中文解释"）。

---

## §5 模型不调用工具

最常见的接入问题，几乎都是工具描述问题。

### 诊断

```bash
# 1. 工具真的注册了吗
curl -s localhost:8787/v1/tools | jq -r '.tools[].name'

# 2. 配置里 agent 的 tools 列表
go run ./cmd/agent-loop list --config agent-loop.yaml

# 3. 追踪里实际发送的工具数量
cat .agent-loop/traces/<runId>.jsonl | jq -r 'select(.type=="model.request") | .data.tools'
```

`data.tools` 是 0 → 配置问题。有工具但模型不调 → 描述问题。

### 描述优化

```go
// ✗ 太短、没触发词、没说何时用
Description: "查订单"

// ✗ 只说了功能，没给格式
Description: "根据订单号查询订单信息"

// ✓ 用途 + 输入格式 + 反例边界
Description: "按订单号查询订单状态、金额与物流单号。订单号形如 A1001 或 #A1001。" +
             "只用于电商订单；查询用户账号请用 crm_lookup_user。"
```

同时检查 system prompt 是否提到这个工具：

```markdown
查询订单信息时使用 lookup_order 工具。不要猜测订单状态。
```

模型对 prompt 里显式点名的工具调用率显著更高。

### TOOL_ARGS_INVALID 反复

模型知道要调，但传不对参数。检查 schema tag：

```go
// ✗ 模型不知道格式
type args struct {
	Date string `json:"date"`
}

// ✓ 给格式和约束
type args struct {
	Date string `json:"date" desc:"日期，格式 YYYY-MM-DD，例如 2024-05-20" pattern:"^\\d{4}-\\d{2}-\\d{2}$"`
}
```

其他原因：

- **枚举没用 `enum` tag**：用 `string` 时模型会自由发挥；
- **嵌套超过 2 层**：模型出错率明显上升；
- **可选参数太多**：模型倾向全填或全不填。

### 可选字段被误判为非法

```
- count: 0 is below minimum 1
```

如果 `count` 是可选字段，加上 `omitempty`：

```go
Count int `json:"count,omitempty" min:"1"`   // 零值时不参与校验
```

框架对 `omitempty` 字段的零值跳过所有范围/长度/enum 校验——
否则模型省略该字段会被误伤（这是开发中实际踩过的坑）。

---

## §6 TOOL_DENIED

```
error [TOOL_DENIED]: path "../../etc/passwd" resolves outside the workspace root
```

| 场景 | 原因 | 修复 |
|---|---|---|
| fs 路径逃逸 | 相对路径跑出 workspace root | 用 root 内的相对路径 |
| `host "x" is not allowed` | `HTTPOptions.AllowHosts` 未包含 | 加白名单 |
| `tool "x" is not permitted` | `policy` 拒绝 | 加到 `policy.Allow` |

注意 `tool "x" is not permitted` 进的是 `tool.denied` 事件
（`IsError: true` 的工具结果），不抛异常。模型会收到提示并可能换路。

如果模型反复撞这个墙，在 prompt 里明确告诉它哪些工具可用。

---

## §7 BUDGET_EXCEEDED

```
error [BUDGET_EXCEEDED]: budget exceeded: turns 12 >= 12
```

| dimension | 修复 |
|---|---|
| `turns` | 提高 `maxTurns`，或修 prompt 让它更快收敛 |
| `toolCalls` | 同上 |
| `inputTokens` | 开压缩、精简工具数量 |
| `outputTokens` | 降低 `maxOutputTokens`，要求更简短 |
| `costUsd` | 换便宜模型、减轮次 |
| `wallClockMs` | 检查慢工具/慢模型 |

**turns 超限但任务没完成**通常是设计问题。看工具调用：

```bash
cat .agent-loop/traces/<runId>.jsonl | jq -r 'select(.type=="tool.call") | .data.name' | uniq -c
```

同一工具被反复调用且参数相近 → 模型在试错，说明工具返回的信息不足。
改进工具 `Content`，而不是加大 `maxTurns`。

> `maxTurns: 1` 只能调用一次模型。若那一轮返回工具调用，结果无法回灌，
> run 会以预算超限结束。需要工具调用时至少设 3。

---

## §8 GUARDRAIL_BLOCKED

```
error [GUARDRAIL_BLOCKED]: blocked by guardrail "injection": possible prompt injection (score 8)
```

确认是否误伤：

```bash
cat .agent-loop/traces/*.jsonl \
  | jq -r 'select(.type=="guardrail.triggered") | "\(.data.id)\t\(.data.reason)"' \
  | sort | uniq -c | sort -rn
```

调优：

```yaml
# 注入：提高阈值（默认 3，越大越宽松）
- { id: injection, kind: prompt-injection, config: { threshold: 6 } }

# PII：去掉误报高的类型
- { id: pii, kind: pii, config: { kinds: [email, phone-cn] } }

# 长度：放宽
- { id: size, kind: max-length, config: { maxChars: 100000 } }

# 降级为 warn，只记录不拦
- { id: size, kind: max-length, action: warn }
```

先全部 `warn` 跑一段，观察 `guardrail.triggered` 的 `reason` 和 `details`，
再针对性收紧。

### PII 没生效？

检查是否显式写了 `mask: false`：

```yaml
- { id: pii, kind: pii, config: { mask: false } }   # ← 只检测，不打码
```

`mask` 默认 `true`（打码）。这是刻意的安全默认——Go 的 `bool` 零值是 `false`，
直接用它会让「未配置」静默变成「只检测」，所以内部用 `*bool`。

---

## §9 流程错误

### FLOW_INVALID（注册时）

```
error [FLOW_INVALID]: invalid flow "x":
  - node "a".next points to unknown node "b"
  - duplicate node id "c"
  - entry node "d" does not exist
```

常见错误：

- 节点改名后忘改 `Next`；
- `BranchNode` 同时配了 `Next`（语义冲突，必须用 routes/else）；
- `ParallelNode` 分支里嵌套 `branch`（用 `SubflowNode` 替代）；
- `LoopNode` 忘了 `MaxIterations`。

### FLOW_NODE_FAILED（运行时）

```
error [FLOW_NODE_FAILED]: flow "support-triage" failed at node "classify": agent "triage" in node "classify" finished with status failed: ...
```

错误信息带**节点 id** 和**根因**。排查：

1. 单独跑这个 agent：`agent-loop run --agent triage --message "..."`；
2. 看该节点的 outputs 和 `ctx.State["__error_<nodeId>"]`；
3. 检查模板引用：`${outputs.x.y}` 里 `y` 是否真的存在。

### 流程提前结束

最后一个执行的节点没有 `Next`。用 `Trace` 确认停在哪：

```go
for _, t := range res.Trace {
	fmt.Println(t.NodeID, t.Status)
}
// normalise ok
// classify ok      ← 停在这里，说明 classify 缺 Next
```

### 模板引用失败

```
node "draft" prompt: unresolved template reference(s): outputs.classify.result.category
```

说明 `outputs.classify` 里没有 `result.category`。检查上游 agent 是否真的调了 `finish`：

```go
// 若模型没调 finish，Structured 为 nil，节点输出是 Output 字符串
flow.AgentNode("classify", "triage", "...")  // → outputs.classify 是 string
eval.Dig(prev, "result.category")            // → 取不到
```

修复：在 prompt 里强制要求调 `finish`。

### 流程无限循环

`MaxSteps`（默认 200）兜住：

```
flow "x" exceeded 200 node transitions (possible infinite cycle)
```

检查 `Next` 是否成了环但没有退出条件。用 `LoopNode` 而不是手写回边。

### map/loop 的 body 拿不到 item

确认用 `${item}` / `${index}`（来自 `__item`/`__index`），
或直接读 `ctx.Items` / `ctx.Index`。

body 节点执行时会拿到一份 State 拷贝（含 `__item`/`__index`/`__prev`），
不会污染外层——这是刻意的，但意味着 body 里对 State 的写入不会传回。
需要回传就把结果作为返回值。

---

## §10 CHECKPOINT_INVALID

```
error [CHECKPOINT_INVALID]: no checkpoint for run "run_abc"
```

| 原因 | 检查 |
|---|---|
| `memory.persist: false` | 改为 true |
| runId 拼错 | `loop.ListRuns()` |
| 快照被清理 | 检查 cron |
| 多实例，快照在别的实例本地盘 | 共享存储或 sticky session |
| 目录权限 | `ls -la .agent-loop/runs` |
| runId 含非法字符 | 只允许 `[A-Za-z0-9_.-]` |

---

## §11 输出被截断

症状：回答在半句话处断掉。

```bash
cat .agent-loop/traces/<runId>.jsonl | jq -r 'select(.type=="model.response") | .data.finishReason'
# "length"  ← 确认
```

```yaml
models:
  - id: fast
    maxOutputTokens: 4096        # 调大

agents:
  - id: writer
    maxOutputTokens: 8192        # agent 级覆盖
```

注意 `budget.maxOutputTokens` 是**累计**上限，长对话会先撞它。

---

## §12 成本异常高

```bash
# 按 run 排序花费
cat .agent-loop/traces/*.jsonl \
  | jq -r 'select(.type=="run.finish") | "\(.data.costUsd)\t\(.data.turns)\t\(.runId)"' \
  | sort -rn | head

# 单次 run 每轮 token
cat .agent-loop/traces/<runId>.jsonl \
  | jq -r 'select(.type=="model.response") | "turn \(.turn): \(.data.usage.inputTokens) in / \(.data.usage.outputTokens) out"'
```

`inputTokens` 逐轮递增是正常的。增长过快时：

1. **上下文膨胀** → 开压缩：

```yaml
memory:
  strategy: token-budget
  keepLastTurns: 6
  compactAfterTokens: 16000
```

2. **工具太多** → 每个工具 schema 约 120 token，8 个就是 1000 固定开销。
   用 `policy.allow` + `agent.tools` 收窄。

3. **工具返回太长** → 检查 `tool.result` 的 `resultLength`：

```bash
cat .agent-loop/traces/*.jsonl \
  | jq -r 'select(.type=="tool.result") | "\(.data.resultLength)\t\(.data.name)"' \
  | sort -rn | head
```

超过 2000 字符的工具应精简 `Content`，详情放 `Data`。

4. **死循环** → `Turns` 异常高 + 相同工具反复。
   `RepeatDetector` 默认 3 次后介入，但不同参数绕圈仍会烧钱。降低 `maxTurns`。

5. **模型选错** → 强模型用在不需要推理的地方。

---

## §13 DATA RACE

`go test -race` 报错。

常见原因：

**1. 并发写 `ctx.State`**

`ParallelNode` / `MapNode` 的分支共享 State（map 不是并发安全的）。
各分支必须用不同 key：

```go
// ✗ 竞争
flow.ParallelNode("fan", "all",
	transform("a", func(ctx) { ctx.State["result"] = "A"; ... }),
	transform("b", func(ctx) { ctx.State["result"] = "B"; ... }),
)

// ✓ 各自独立 key，或用返回值
flow.ParallelNode("fan", "all",
	transform("a", func(ctx) (any, error) { return "A", nil }),
	transform("b", func(ctx) (any, error) { return "B", nil }),
)
```

> `MapNode` 的每个 item 已经拿到一份 State 拷贝，所以 item 之间安全。
> `ParallelNode` 的分支**共享**同一个 State。

**2. 在事件 listener 里写共享变量**

事件是同步派发的，但如果 listener 自己开 goroutine 写外部变量就会竞争：

```go
var count int   // 被多个 run 的 listener 写
listener := func(ev core.Event) {
	count++      // ✗ 需要 atomic 或 mutex
}
```

用 `sync/atomic` 或 `sync.Mutex`：

```go
var count atomic.Int64
listener := func(ev core.Event) {
	count.Add(1)
}
```

**3. 自定义 Store 没加锁**

`RunStore.Save` / `Load` 会被并发调用。内存实现必须加锁（见 `memory.MemoryStore`）。

---

## §14 中文乱码

症状：输出里出现 `æµ‹è¯•`。

原因通常是 **HTTP 响应头缺少 charset**。框架内置的 `writeJSON` 已设置
`application/json; charset=utf-8`，SSE 是 `text/event-stream; charset=utf-8`。
如果自己包了一层路由，确认：

```go
w.Header().Set("content-type", "application/json; charset=utf-8")
```

也可能是终端 locale：

```bash
echo $LANG
export LANG=C.UTF-8
```

---

## 通用排查流程

1. **`agent-loop validate --config <file>`** — 排除配置问题。
2. **`agent-loop run --agent <id> --message "..." --verbose`** — 复现最小场景。
3. **看 `result.Status` 和 `result.Error.Code`** — 定位到本文对应小节。
4. **看追踪文件** — `finishReason`、`tool.call` 序列、`usage`。
5. **看 `result.ToolCalls`** — 参数对不对、`IsError` 是否 true。
6. **隔离**：换成 MockProvider 跑同一配置，确认是框架问题还是 provider 问题。

```go
reg := model.NewProviderRegistry()
reg.Set("mock", providers.NewMock("mock", nil, "test"))
loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Providers: reg})
```

如果 mock 下正常、真实模型下异常，问题在 prompt / 工具描述 / 模型能力，不在框架。

7. **`go test -race ./...`** — 怀疑并发问题时先跑这个。
