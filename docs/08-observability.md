# 08 · 可观测性

一次 run 产生一条**有序事件流**。日志、追踪文件、SSE、评测记录都订阅同一条流，
所以任何地方看到的信息都一致。

---

## 事件模型

```go
type Event struct {
	Seq   int            `json:"seq"`      // run 内单调递增，从 1 开始
	Type  EventType      `json:"type"`
	At    string         `json:"at"`       // RFC3339Nano
	RunID string         `json:"runId"`
	Turn  int            `json:"turn,omitempty"`
	Data  map[string]any `json:"data"`
}
```

### 事件全表

| type | 时机 | 关键 data |
|---|---|---|
| `run.start` | run 开始 | `agentId`, `model`, `inputLength` |
| `run.finish` | 正常结束 | `status`, `turns`, `usage`, `costUsd`, `durationMs`, `toolCalls` |
| `run.error` | 失败 | `code`, `message`, `details` |
| `turn.start` | 每轮开始 | `turn`, `messages` |
| `turn.finish` | 每轮结束 | `turn`, `reason`（`no_tool_calls`/`tool_calls`/`stop_requested`）|
| `model.request` | 调模型前 | `model`, `messages`, `tools` |
| `model.response` | 模型返回 | `model`, `finishReason`, `contentLength`, `toolCalls`, `usage`, `costUsd`, `latencyMs` |
| `model.retry` | 重试/降级 | `model`, `attempt`, `delayMs`, `error` 或 `fallbackFrom`/`fallbackTo` |
| `tool.call` | 工具调用前 | `turn`, `name`, `callId`, `args` |
| `tool.result` | 工具返回 | `turn`, `name`, `isError`, `durationMs`, `resultLength` |
| `tool.error` | 工具抛错 | `turn`, `name`, `code`, `message` |
| `tool.denied` | 被策略拒绝 | `turn`, `name`, `reason` |
| `guardrail.triggered` | 防护命中 | `id`, `stage`, `action`, `reason`, `details` |
| `budget.warning` | 接近上限 | `dimension`, `state` |
| `approval.requested` | 请求审批 | `toolName`/`node`, `reason`/`question` |
| `approval.resolved` | 审批结果 | `approved` |
| `flow.node.start` | 节点开始 | `flow`, `node`, `kind`, `visit` |
| `flow.node.finish` | 节点结束 | `flow`, `node`, `status`, `durationMs` |
| `flow.edge` | 控制转移 | `flow`, `from`, `to` |
| `flow.branch` | 分支选择 | `flow`, `node`, `to` |
| `checkpoint.saved` | 快照落盘 | — |
| `log` | 内部调试 | `level`, `msg`, 任意字段 |

---

## 订阅

```go
result, _ := loop.Run(ctx, "support", runner.Input{Message: msg}, runtime.RunOptions{
	OnEvent: func(ev core.Event) {
		switch ev.Type {
		case core.EventToolCall:
			log.Printf("[turn %v] → %v", ev.Data["turn"], ev.Data["name"])
		case core.EventModelResp:
			usage := ev.Data["usage"].(model.Usage)
			log.Printf("  tokens: %d/%d", usage.InputTokens, usage.OutputTokens)
		}
	},
})
```

全局监听（对所有 run 生效）：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
	Config: cfg,
	Listeners: []core.Listener{
		func(ev core.Event) {
			if ev.Type == core.EventRunError {
				alerting.Fire(ev.RunID, ev.Data)
			}
		},
	},
})
```

监听器**同步执行**，必须快。要写文件/发 HTTP 请自己放进缓冲或 goroutine。
listener panic 会被隔离（`recover`），不会让 run 失败。

---

## JSONL 追踪

`observability.trace: true`（默认）时，每次 run 写一个文件：

```
.agent-loop/traces/<runId>.jsonl
```

一行一个事件，已按 `redactKeys` 脱敏：

```json
{"seq":1,"type":"run.start","at":"2024-05-20T10:00:00.000Z","runId":"run_abc","data":{"agentId":"support","model":"fast","inputLength":42}}
{"seq":5,"type":"tool.call","at":"...","runId":"run_abc","turn":1,"data":{"name":"lookup_order","callId":"c1","args":{"orderId":"A1001"}}}
{"seq":6,"type":"tool.result","at":"...","runId":"run_abc","turn":1,"data":{"name":"lookup_order","isError":false,"durationMs":142,"resultLength":86}}
```

### 常用查询

```bash
# 某次 run 的时间线
cat .agent-loop/traces/run_abc.jsonl | jq -r '
  if .type=="model.response" then "  turn \(.turn): \(.data.usage.inputTokens)+\(.data.usage.outputTokens) tok  $\(.data.costUsd)"
  elif .type=="tool.call" then "    -> \(.data.name)"
  elif .type=="tool.result" then "    <- \(.data.name) \(.data.durationMs)ms"
  else .type end'

# 最慢的 10 次工具调用
cat .agent-loop/traces/*.jsonl | jq -r 'select(.type=="tool.result") | "\(.data.durationMs)\t\(.data.name)"' \
  | sort -rn | head -10

# 每个 run 的总花费
cat .agent-loop/traces/*.jsonl | jq -r 'select(.type=="run.finish") | "\(.runId)\t\(.data.costUsd)\t\(.data.turns)"' \
  | sort -k2 -rn | head -20

# 失败分布
cat .agent-loop/traces/*.jsonl | jq -r 'select(.type=="run.error") | .data.code // "unknown"' \
  | sort | uniq -c

# 工具调用排行
cat .agent-loop/traces/*.jsonl | jq -r 'select(.type=="tool.call") | .data.name' | sort | uniq -c | sort -rn
```

---

## 日志

```yaml
observability:
  logLevel: info        # debug | info | warn | error | silent
  jsonLogs: true        # true = 每行一个 JSON
```

```json
{"ts":"2024-05-20T10:00:00.123Z","level":"error","msg":"run failed","runId":"run_abc","agent":"support","code":"BUDGET_EXCEEDED"}
```

事件到日志的映射（`runtime.logMirror`，仅在 `logLevel: debug` 时订阅）：

| 事件 | 级别 |
|---|---|
| `run.error` / `tool.error` | error |
| `guardrail.triggered` / `budget.warning` / `tool.denied` | warn |
| 其余 | debug |

默认 `info` 级别下正常流程不打日志，细节在追踪文件里。调试时设 `debug`。

### 自定义 logger

```go
logger := core.NewLogger(core.LoggerOptions{
	Level:    core.ParseLogLevel("info"),
	JSON:     true,
	Out:      os.Stdout,
	ErrOut:   os.Stderr,
	Bindings: map[string]any{"service": "agent-loop", "env": "prod"},
})

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Logger: logger})
```

接 zap/slog：实现 `core.Logger` 接口（5 个方法）即可：

```go
type slogAdapter struct{ l *slog.Logger }

func (s slogAdapter) Debug(msg string, f map[string]any) { s.l.Debug(msg, toArgs(f)...) }
func (s slogAdapter) Info(msg string, f map[string]any)  { s.l.Info(msg, toArgs(f)...) }
func (s slogAdapter) Warn(msg string, f map[string]any)  { s.l.Warn(msg, toArgs(f)...) }
func (s slogAdapter) Error(msg string, f map[string]any) { s.l.Error(msg, toArgs(f)...) }
func (s slogAdapter) With(b map[string]any) core.Logger  { return slogAdapter{l: s.l.With(toArgs(b)...)} }
```

### 脱敏

`redactKeys` 大小写不敏感，写追踪文件前深度替换：

```yaml
observability:
  redactKeys: [apiKey, authorization, password, token, secret, cookie, sessionId]
```

```json
{"headers":{"authorization":"[redacted]","content-type":"application/json"}}
```

**注意**：只作用于键名匹配。密钥出现在自由文本里（如工具返回 `"your key is sk-xxx"`）
需要用 `secret-leak` guardrail。

---

## SSE 实时流

```bash
curl -N -X POST localhost:8787/v1/runs \
  -H 'content-type: application/json' \
  -H 'accept: text/event-stream' \
  -d '{"agent":"support","message":"hi"}'
```

```
: connected

event: run.start
data: {"seq":1,...}

event: turn.start
data: {...}

event: model.response
data: {...}

event: result
data: {"runId":"run_abc","status":"completed","output":"...",...}
```

事件名 = `type`，最后一帧固定 `event: result`（异常时 `event: error`）。

**实现要点**：`streamRun` 在事件回调里**同步写帧**。原因：

- 事件总线是同步派发的，同步写保证帧序与 `seq` 一致；
- 用 goroutine 消费会与主流程竞争，实测会丢帧（第一版只吐出了 `result` 一帧，
  `TestSSEStreamsOrderedEvents` 抓到了）；
- 客户端断开时 write 返回错误，请求 context 已被 cancel，run 会自然停止。

### 浏览器端

```js
const res = await fetch('/v1/runs', {
  method: 'POST',
  headers: { 'content-type': 'application/json', accept: 'text/event-stream' },
  body: JSON.stringify({ agent: 'support', message }),
});

const reader = res.body.getReader();
const decoder = new TextDecoder();
let buffer = '';

for (;;) {
  const { done, value } = await reader.read();
  if (done) break;
  buffer += decoder.decode(value, { stream: true });

  const frames = buffer.split('\n\n');
  buffer = frames.pop() ?? '';
  for (const frame of frames) {
    const eventLine = frame.split('\n').find((l) => l.startsWith('event: '));
    const dataLine = frame.split('\n').find((l) => l.startsWith('data: '));
    if (!eventLine || !dataLine) continue;
    const event = eventLine.slice(7);
    const payload = JSON.parse(dataLine.slice(6));
    if (event === 'result') return payload;
    console.log(event, payload.data);
  }
}
```

---

## 接监控

### Prometheus

```go
var (
	runs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_runs_total",
	}, []string{"agent", "status"})
	cost = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_cost_usd_total",
	}, []string{"agent", "model"})
	latency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "agent_run_duration_seconds",
		Buckets: []float64{0.5, 1, 5, 15, 60},
	}, []string{"agent"})
)

listener := func(ev core.Event) {
	switch ev.Type {
	case core.EventRunFinish:
		agent, _ := ev.Data["agentId"].(string)
		runs.WithLabelValues(agent, fmt.Sprint(ev.Data["status"])).Inc()
		if c, ok := ev.Data["costUsd"].(float64); ok {
			cost.WithLabelValues(agent, fmt.Sprint(ev.Data["model"])).Add(c)
		}
		if ms, ok := ev.Data["durationMs"].(int64); ok {
			latency.WithLabelValues(agent).Observe(float64(ms) / 1000)
		}
	}
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Listeners: []core.Listener{listener}})
```

### OpenTelemetry

```go
tracer := otel.Tracer("agent-loop")
spans := sync.Map{}

listener := func(ev core.Event) {
	key := fmt.Sprintf("%s:%s", ev.RunID, ev.Type)
	switch ev.Type {
	case core.EventRunStart:
		ctx, span := tracer.Start(context.Background(), "agent.run",
			trace.WithAttributes(attribute.String("agent", fmt.Sprint(ev.Data["agentId"]))))
		_ = ctx
		spans.Store(ev.RunID, span)
	case core.EventToolCall:
		_, span := tracer.Start(context.Background(), "tool."+fmt.Sprint(ev.Data["name"]))
		spans.Store(key, span)
	case core.EventToolResult:
		if raw, ok := spans.LoadAndDelete(key); ok {
			raw.(trace.Span).End()
		}
	case core.EventRunFinish, core.EventRunError:
		if raw, ok := spans.LoadAndDelete(ev.RunID); ok {
			raw.(trace.Span).SetAttributes(attribute.Float64("cost_usd", num(ev.Data["costUsd"])))
			raw.(trace.Span).End()
		}
	}
}
```

---

## 成本归因

`RunResult.CostUSD` 是单次 run 成本。业务维度归因用 `Meta`：

```go
loop.Run(ctx, "support", runner.Input{
	Message: msg,
	Meta: map[string]any{
		"tenant":   user.TenantID,
		"userId":   user.ID,
		"feature":  "ticket-reply",
		"ticketId": ticket.ID,
	},
}, runtime.RunOptions{})
```

`Meta` 写进快照和 `RunResult.Meta`。统计：

```bash
cat .agent-loop/runs/*.json \
  | jq -r '"\(.meta.tenant // "unknown")\t\(.costUsd)"' \
  | awk '{c[$1]+=$2} END {for (t in c) printf "%s\t%.4f\n", t, c[t]}' \
  | sort -k2 -rn
```

---

## 排查 checklist

1. **`Status` 和 `Error.Code`** — 模型问题 / 预算问题 / 防护问题。
2. **`ToolCalls`** — 调了什么、参数对不对、是否 `IsError`。
3. **`Turns` 与 `Usage`** — 是否异常多轮（死循环）、token 是否暴涨。
4. **追踪文件** — `model.response` 的 `finishReason`：
   - `length` = 输出被截断（调大 `maxOutputTokens`）
   - `tool_calls` 但工具全失败 = 工具描述或 schema 有问题
   - `stop` 但输出不符合预期 = prompt 问题
5. **`guardrail.triggered`** — 是否被误伤。
6. **`model.retry`** — provider 是否不稳定。

详见 [13-troubleshooting.md](13-troubleshooting.md)。
