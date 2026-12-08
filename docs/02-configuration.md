# 02 · 配置参考

配置是一个 YAML（也支持 JSON）对象，schema 定义在 `config/schema.go`。
**所有字段都有默认值**：空文件加上 `providers`/`models`/`agents` 就能跑。

加载流程（`config/loader.go`）：

```
NewDefaults()  →  配置文件  →  extends  →  Overrides  →  AGENT_LOOP_* 环境变量
                                                          │
                      ${ENV} 插值 → map 合并 → JSON 解码 → 交叉校验 → 内联 prompt
```

关键规则：

1. **未知字段直接报错**（`DisallowUnknownFields`）。拼错的字段在 `validate` 阶段暴露，
   不会静默失效。
2. **数组整体替换**；带 `id` 的对象数组（`models`/`agents`/`guardrails`）按 `id` 逐项深合并。
3. **配置里不写密钥**。用 `apiKeyEnv`，或 `${VAR}` 插值。
4. **相对路径基于配置文件所在目录**（`cfg.Root`）。
5. **零值不等于「未设置」**。需要区分的字段用指针（`*bool`/`*float64`），并配 `IsEnabled()` 之类访问器。

---

## 顶层结构

```yaml
version: 1          # 必填，字面量 1
defaults: {}        # 全局兜底：model / budget / retry / policy
providers: {}       # 上游连接
models: []          # 模型别名
agents: []          # 智能体
guardrails: []      # 输入输出防护
memory: {}          # 会话与长期记忆
observability: {}   # 日志与追踪
server: {}          # HTTP
custom: {}          # 业务自定义，透传给工具/流程
```

---

## providers

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `kind` | `openai`/`anthropic`/`mock`/`custom` | `openai` | 适配器 |
| `baseUrl` | string | 官方地址 | 兼容网关填这里 |
| `apiKey` | string | — | 不推荐，优先 `apiKeyEnv` |
| `apiKeyEnv` | string | — | 从这个环境变量读密钥 |
| `headers` | map | `{}` | 附加请求头 |
| `apiVersion` | string | `2023-06-01` | 仅 anthropic |
| `timeout` | duration | `120s` | 单请求超时，支持 `500ms`/`30s`/`2m`/`1h30m` |
| `extraBody` | map | `{}` | 合并进请求体（如 `reasoning_effort`） |

```yaml
providers:
  openai:
    kind: openai
    apiKeyEnv: OPENAI_API_KEY
    headers:
      x-tenant-id: acme

  internal-gw:
    kind: openai
    baseUrl: http://llm-gateway.internal/v1
    apiKeyEnv: GW_TOKEN
    timeout: 180s
    extraBody:
      reasoning_effort: medium
```

`apiKeyEnv` 在加载时解析成 `apiKey`；变量缺失时 `apiKey` 为空，
请求会得到明确的 401（`PROVIDER_ERROR`），而不是启动崩溃。

---

## models

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `id` | string | **必填** | 逻辑别名 |
| `model` | string | **必填** | 上游真实模型名 |
| `provider` | string | **必填** | 引用 `providers` 的 key |
| `contextWindow` | int | `128000` | 预算与压缩判断用 |
| `maxOutputTokens` | int | `4096` | 单次回复上限 |
| `temperature` | float | `0.2` | 0–2；显式 `0` 会被保留 |
| `topP` | float | — | |
| `supportsTools` | *bool | `true` | 不支持工具的模型别配 agent tool |
| `supportsVision` | *bool | `false` | |
| `supportsStreaming` | *bool | `true` | |
| `pricing` | object | — | 成本核算 |
| `fallback` | string[] | `[]` | 降级链 |
| `tags` | string[] | `[]` | |

```yaml
pricing:
  inputPerMTok: 0.15        # 每百万输入 token 美元价
  outputPerMTok: 0.6
  cacheReadPerMTok: 0.075   # 可选
```

没有 `pricing` 时成本记为 0，token 仍统计。**生产环境都配上**，否则 `maxCostUsd` 不生效。

---

## agents

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `id` | string | **必填** | `loop.Run(ctx, id, ...)` |
| `description` | string | — | |
| `model` | string | **必填** | |
| `systemPrompt` | string | — | |
| `systemPromptFile` | string | — | 从文件读（优先），适合 git 管理长 prompt |
| `tools` | string[] | `[]` | 暴露给模型；**空 = 全部** |
| `policy` | object | — | 工具权限 |
| `budget` / `retry` | object | — | 覆盖 defaults |
| `guardrails` | string[] | `[]` | 该 agent 优先使用的 guardrail id |
| `temperature` / `maxOutputTokens` | | — | 覆盖模型默认 |
| `tags` | string[] | `[]` | |

```yaml
agents:
  - id: support-triage
    description: 工单分类
    model: fast
    systemPromptFile: prompts/triage.md
    tools: [finish, state_set, state_get]
    policy:
      allow: [finish, state_set, state_get]
      maxOutputChars: 4000
    budget:
      maxTurns: 3
      maxCostUsd: 0.05
      maxWallClock: 30s
    tags: [support, classification]
```

> ⚠️ `tools: []` 意味着「全部工具可见」。最小权限要显式列出，
> 并且同时用 `policy.allow`（`tools` 控制可见，`policy.allow` 控制可执行）。

---

## policy

```yaml
policy:
  allow: [lookup_order, finish]   # 非空 = 严格白名单
  deny: [fs_delete]               # 永远优先于 allow
  requireApproval: [refund_order] # 需要人工确认
  timeouts:
    http_request: 15s             # 单工具超时覆盖
  maxOutputChars: 8000            # 单次工具结果回灌上限
```

判定顺序（`runner/policy.go`）：

```
1. deny 命中（含 '*'）   → 拒绝，把提示文本喂回模型
2. allow 非空且未命中    → 拒绝
3. requireApproval 命中  → 走审批；无 approver 时默认拒绝
4. 其余                 → 放行
```

被拒绝**不会中断 run**：模型收到 `Tool "x" is not permitted: ...` 后可以换路。
拒绝是反馈，不是崩溃。

---

## budget

| 字段 | 默认 | 检查时机 |
|---|---|---|
| `maxTurns` | 12 | 每轮开始前 |
| `maxToolCalls` | 40 | 每次工具调用前 |
| `maxInputTokens` | 400000 | 每轮开始前 |
| `maxOutputTokens` | 32000 | 每轮开始前 |
| `maxCostUsd` | 2 | 每轮开始前 |
| `maxWallClock` | 5m | 每轮开始前 |
| `warnAtRatio` | 0.8 | 达比例发 `budget.warning`（每维度一次）|

超限返回 `BUDGET_EXCEEDED`，run `failed`，但**已完成的工作保留**在 `result.ToolCalls` 与快照里。

> `maxTurns: 1` 意味着只能调用一次模型。若那一轮模型返回了工具调用，结果无法回灌，
> run 会以预算超限结束。需要工具调用时至少设 3。

---

## retry

```yaml
retry:
  attempts: 3        # 含首次
  base: 400ms        # 指数退避基数
  max: 8s            # 单次延迟上限
  jitter: 0.25       # 0–1 抖动
```

实际延迟 = `min(max, base * 2^(attempt-1)) * (1 + random*jitter)`。
429 带 `Retry-After` 时优先采用。

只对 `retryable: true` 的错误重试（限流、5xx、超时）。鉴权失败、参数错误不重试。

---

## guardrails

```yaml
guardrails:
  - id: pii
    kind: pii               # 内置类型
    stage: input            # input | preTool | postTool | output
    action: redact          # block | redact | warn
    config: { kinds: [email, phone-cn] }
    enabled: true
```

| `stage` | 检查对象 | 允许 action |
|---|---|---|
| `input` | 用户输入 | block / redact / warn |
| `preTool` | 工具参数 JSON | 同上 |
| `postTool` | 工具返回内容 | **只能 redact / warn** |
| `output` | 最终答复 | block / redact / warn |

> `postTool` 禁止 `block` 是刻意的：此时对话里已有 `assistant.tool_calls`，
> 中断会留下没有对应结果的调用，下一次请求必然被 provider 拒。
> 配置成 `block` 会在校验阶段报错。

内置 `kind`：`pii` / `prompt-injection` / `max-length` / `deny-topics` / `secret-leak`。

**注意 `pii` 的 `mask` 字段语义**：不写 = 打码（安全默认）；显式写 `mask: false` = 只检测。

---

## memory

```yaml
memory:
  strategy: token-budget     # sliding-window | summary | token-budget
  keepLastTurns: 8
  compactAfterTokens: 24000
  reserveForOutput: 2000
  persist: true
  dir: .agent-loop/runs
  longTerm:
    enabled: false
    dir: .agent-loop/memory
    maxEntries: 500
```

| `strategy` | 行为 |
|---|---|
| `sliding-window` | 只留最近 N 轮，最省，会丢早期上下文 |
| `token-budget` | 从后往前装到阈值，插一行省略提示（无额外模型调用）|
| `summary` | 丢弃部分先摘要再放回（多一次模型调用，需注入 summarizer）|

三种都**以「段」为单位丢弃**，保证 `assistant.tool_calls` 与对应 `tool` 结果不被拆开。

---

## observability

```yaml
observability:
  logLevel: info             # debug | info | warn | error | silent
  jsonLogs: true             # false = 人读格式
  trace: true
  traceDir: .agent-loop/traces
  redactKeys: [apiKey, authorization, password, token, secret, cookie]
```

`redactKeys` 大小写不敏感，命中键的值在追踪文件与日志里替换为 `[redacted]`。

---

## server

```yaml
server:
  host: 127.0.0.1
  port: 8787
  apiKey: ${AGENT_LOOP_API_KEY}   # 设置后 /v1/** 需要 Bearer
  cors: false
  maxBodyBytes: 1000000
```

---

## custom

任何不属于框架的配置放这里，运行时通过 `tool.Context.Config` 或 `flow.Context.Config` 访问：

```yaml
custom:
  tenant: acme
  crmBaseUrl: https://crm.internal/api
  httpAllowHosts: [api.internal, crm.internal]
  refund:
    autoApproveUnderUsd: 50
    requireManagerAboveUsd: 500
```

```go
Execute: func(ctx *tool.Context, args Args) (tool.Result, error) {
	refund, _ := ctx.Config["refund"].(map[string]any)
	limit, _ := refund["autoApproveUnderUsd"].(float64)
	if args.AmountUSD > limit && ctx.RequestApproval == nil {
		return tool.Result{Content: "需要人工审批", IsError: true}, nil
	}
	// ...
}
```

好处：**业务常量与代码解耦**，改限额无需改代码。

---

## 环境变量

| 变量 | 作用 |
|---|---|
| `AGENT_LOOP_MODEL` | 覆盖 `defaults.model` |
| `AGENT_LOOP_LOG_LEVEL` | 覆盖 `observability.logLevel` |
| `AGENT_LOOP_SERVER_PORT` | 覆盖 `server.port` |
| `AGENT_LOOP_SERVER_HOST` | 覆盖 `server.host` |
| `AGENT_LOOP_API_KEY` | 覆盖 `server.apiKey` |
| `AGENT_LOOP_MAX_TURNS` | 覆盖 `defaults.budget.maxTurns` |
| `AGENT_LOOP_MAX_COST_USD` | 覆盖 `defaults.budget.maxCostUsd` |
| `AGENT_LOOP_PROVIDER_API_KEY` | 快捷配置默认 openai provider |
| `${ANY_VAR}` | 任意位置插值，支持 `${VAR:-默认值}` |

环境变量优先级最高，容器里按环境覆盖无需改文件。

---

## 多环境

```go
cfg, err := config.Load(config.LoadOptions{
	Path:              "config/base.yaml",
	Extends:           []string{fmt.Sprintf("config/%s.yaml", os.Getenv("ENV"))},
	ApplyEnvOverrides: true,
	ResolvePromptFiles: true,
})
```

`extends` 后合并，优先级更高；带 `id` 的数组按 id 深合并：

```yaml
# prod.yaml：只改 budget，保留 agent 其他字段
agents:
  - id: support-triage
    budget:
      maxCostUsd: 1.0
```

---

## 校验

```bash
go run ./cmd/agent-loop validate --config agent-loop.yaml
```

`validate` 捕获：

- 未知字段（拼写错误）
- `model.provider` 指向不存在的 provider
- `fallback` 指向不存在的 model
- `defaults.model` 不存在
- `agent.model` / `agent.guardrails` 引用不存在
- `postTool` + `action: block` 非法组合
- `systemPromptFile` 不存在
- 重复的 model / agent / guardrail id
- `memory.compactAfterTokens` 非正数

所有问题一次性列出，带精确路径：

```
invalid configuration:
  - model "fast" references unknown provider "opnai" (known: openai, qwen)
  - agent "triage" references unknown model "fsat"
```

---

## 在代码里构造配置

不需要文件时（测试、多租户动态配置）：

```go
cfg := config.NewDefaults()
cfg.Providers = map[string]config.Provider{"mock": {Kind: config.ProviderMock}}
cfg.Models = []config.Model{{ID: "fast", Model: "mock-1", Provider: "mock"}}
cfg.Agents = []config.Agent{{ID: "a", Model: "fast", SystemPrompt: "hi"}}

if err := config.Validate(&cfg); err != nil {
	log.Fatal(err)
}
```

`config.NewDefaults()` 返回完整可用配置，直接改字段即可，
`config.Validate` 提供与文件加载相同的交叉校验。
