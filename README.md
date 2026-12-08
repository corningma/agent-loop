# agent-loop (Go)

企业级 LLM Agent 运行时。用配置驱动把「模型 + 工具 + 流程」组装成可上线的业务流程，
接入新业务通常是加一段 YAML + 一个 flow，而不是改框架。

这是 TypeScript 版本的 Go 重构版：**零第三方依赖**（除配置解析用的 `yaml.v3`），
单二进制部署，`-race` 全绿。

```bash
go build ./...
go test ./...            # 195 tests
go test -race ./...      # no data races

# 验证配置：trip-flow 有自己的 module（内置 Go action），必须进目录跑
cd examples/trip-flow && go run . -mock -dry-run -choices "train,confirm,hotel-a"
```

## 安装

```bash
# 作为库引入
go get github.com/corningma/agent-loop@latest

# 或只装 CLI
go install github.com/corningma/agent-loop/cmd/agent-loop@latest
```

module path 是 `github.com/corningma/agent-loop`。`temporal/` 和
`examples/trip-flow/` 是**独立 module**（各自有 `go.mod`），不被主 module 拖进来。

---

## 为什么有 Go 版

| | TypeScript 版 | Go 版 |
|---|---|---|
| 部署 | node + node_modules | 单静态二进制（~10MB） |
| 启动 | ~200ms | ~5ms |
| 依赖 | zod / yaml / zod-to-json-schema | 仅 `yaml.v3` |
| 类型 | zod 运行时校验 + TS 静态类型 | Go 结构体 + tag 校验，编译期全量检查 |
| 并发 | Promise（单线程） | goroutine，`parallel`/`map` 真并发 |
| 内存 | 需调优 | 数百 MB 也稳 |
| 生态对接 | HTTP/CLI | 可直接作为库嵌入现有 Go 服务 |

两者配置格式、HTTP 协议、事件模型**完全一致**，可以混跑：
Go 版做在线服务，TS 版做前端侧原型。

---

## 架构

```
                    ┌──────────────────────────────────────────┐
  agent-loop.yaml ─▶│ config.Load()  yaml→map→默认值→校验       │
                    └───────────────┬──────────────────────────┘
                                    ▼
                    ┌──────────────────────────────────────────┐
                    │ runtime.Build()  依赖装配（唯一入口）      │
                    └───┬──────────┬───────────┬───────────┬───┘
                        ▼          ▼           ▼           ▼
              ProviderRegistry ModelRegistry ToolRegistry FlowRegistry
                        │          │           │           │
                        └────┬─────┘           │           │
                             ▼                 │           │
                     ┌──────────────┐          │           │
                     │  model.Router│◀─────────┘           │
                     │ 重试/降级/计费│                      │
                     └──────┬───────┘                      │
                            ▼                              │
   ┌────────────────────────────────────────────┐          │
   │ runner.Runner（单次 run 的主循环）           │          │
   │  预算 → 压缩 → 模型 → 策略 → 防护 → 工具     │          │
   └───────┬────────────────────────────────────┘          │
           ▼                                               ▼
   ┌──────────────┐                          ┌────────────────────┐
   │ memory       │                          │ flow.Executor       │
   │ Conversation │                          │ 节点图/分支/并发/审批│
   └──────────────┘                          └────────────────────┘
           └──────────────┬────────────────────────────────┘
                          ▼
                  core.EventBus ──▶ Logger / Tracer / SSE
```

依赖方向严格单向：`core` ← `config`/`model`/`tool`/`guardrail`/`memory` ← `runner`/`flow` ← `runtime` ← `server`/`cmd`。
`runner` 不 import `guardrail`（用本地接口桥接），`flow` 不 import `tool`（用函数注入），
所以每一层都能独立测试。

### 目录

```
core/        错误分类、事件总线、日志、重试/超时、ID
config/      schema、默认值、加载合并、env 插值、校验、声明式 pipeline
expr/        声明式 pipeline 用的表达式引擎（无第三方依赖）
model/       Provider 接口、OpenAI/Anthropic/Mock/CLI-agent、路由（重试+降级+计费）
tool/        反射生成 JSON Schema、tag 校验、注册表
tool/builtin fs / http / state / finish / ask_human
guardrail/   四阶段管道 + PII/注入/长度/敏感词/密钥泄露
memory/      分段压缩、快照存储、长期记忆
runner/      主循环、预算、策略、循环检测
flow/        10 种节点、校验、执行器、模板、本地 action 注册
mcp/         MCP 客户端：把外部 JSON-RPC 服务接成工具
skill/       提示词文档注入（按 agent 挂载）
runtime/     装配、门面 Loop、声明式 pipeline 编译、JSONL 追踪
server/      零依赖 HTTP + SSE（含 choose 节点的人工选择通道）
eval/        评测框架与断言
cmd/         CLI
temporal/    可选独立模块：把 flow 跑在 Temporal 上
internaltest/ 测试脚手架（mock provider）
```

---

## 60 秒上手

### 1. 最小配置

```yaml
version: 1

providers:
  openai:
    kind: openai
    apiKeyEnv: OPENAI_API_KEY   # 密钥只从环境变量读

models:
  - id: fast
    model: gpt-4o-mini
    provider: openai
    pricing: { inputPerMTok: 0.15, outputPerMTok: 0.6 }

agents:
  - id: assistant
    model: fast
    systemPrompt: 你是一个严谨的客服助手。信息不足时明确说不知道。
    tools: [finish]
```

### 2. 跑起来

```bash
export OPENAI_API_KEY=sk-...
go run ./cmd/agent-loop validate --config agent-loop.yaml
go run ./cmd/agent-loop run --agent assistant --message "发票抬头开错了怎么办"
```

### 3. 或作为库嵌入

```go
cfg, err := config.Load(config.LoadOptions{Path: "agent-loop.yaml", ApplyEnvOverrides: true, ResolvePromptFiles: true})
if err != nil {
    log.Fatal(err)
}
loop, err := runtime.Build(runtime.BuildOptions{
    Config:   cfg,
    Tools:    []*tool.Registered{myTool},          // 你的业务工具
    Flows:    []*flow.Definition{myFlow},          // 你的流程
    Builtins: &toolbuiltin.Options{WorkspaceRoot: cfg.Root, Control: true, Scratchpad: true},
})
if err != nil {
    log.Fatal(err)
}
defer loop.Close()

result, err := loop.Run(ctx, "assistant", runner.Input{Message: "你好"}, runtime.RunOptions{})
fmt.Println(result.Status, result.Output, result.Structured, result.CostUSD)
```

### 4. 起服务

```go
srv := server.New(loop, cfg.Server, loop.Logger())
http.ListenAndServe(cfg.Server.Addr(), srv.Handler())
```

```bash
curl -X POST localhost:8787/v1/runs -H 'content-type: application/json' \
  -d '{"agent":"assistant","message":"你好"}'
```

---

## 核心能力对照

| 能力 | 位置 | 说明 |
|---|---|---|
| 工具调用循环 | `runner` | 模型→工具→结果→模型，直到无工具调用或调 `finish` |
| 预算熔断 | `runner.Budget` | 轮次/工具数/token/成本/时长六个维度 |
| 工具权限 | `runner.EvaluatePolicy` | deny 优先、allow 白名单、requireApproval 人审 |
| 循环检测 | `runner.RepeatDetector` | 同工具同参数重复 3 次即警告 |
| 多模型降级 | `model.Router` | 限流/5xx 重试 → 硬失败降级 fallback 链 |
| 外部 agent CLI | `model/providers/cliagent` | 把 pi / codebuddy 等包成 Provider，CLI 自带工具循环 |
| 声明式流程 | `config.Pipeline` + `expr` | 纯 YAML 写流程，表达式做条件，无需写 Go |
| 持久化执行 | `temporal/`（独立模块） | 可选接入 Temporal：崩溃重派、长任务心跳、flow 级 resume |
| 四阶段防护 | `guardrail.Pipeline` | input / preTool / postTool / output |
| 上下文压缩 | `memory.Compact` | 按「段」丢弃，保证 tool_calls 与结果不分离 |
| 快照恢复 | `memory.RunStore` | 原子写盘，支持 `loop.Resume`，checkpoint 记录已解析的后继节点 |
| 人工选择 | `flow.KindChoose` + `server` | 流程可阻塞等人选：SSE 推选项，`POST /answer` 回填 |
| 外部工具 | `mcp` | 把 MCP server 接成工具，按 agent 白名单收窄 |
| 提示词技能 | `skill` | Markdown 技能文档，按 agent 挂载进 systemPrompt |
| 流程编排 | `flow` | agent/tool/transform/branch/parallel/approval/map/loop/subflow/choose |
| 可观测 | `core.EventBus` | 有序事件流 + JSONL 追踪 + 日志脱敏 |
| 评测 | `eval` | 断言套件，可作 CI 门禁 |
| HTTP + SSE | `server` | 8 个端点，零依赖 |

---

## Go 版本的设计取舍

**1. 配置用「默认值 + JSON round-trip」而不是指针满天飞**

`config.NewDefaults()` 返回完整配置，`decode` 把 YAML→map→JSON→结构体解码到这份默认值上，
所以未出现的字段保留默认。缺点是无法区分「显式 0」和「未设置」，因此真正需要区分的
字段用指针（`*bool`、`*float64`），并配套 `IsEnabled()` / `Persists()` 之类的访问器。

**2. 工具参数用反射推导 JSON Schema**

`tool.Define[Args]` 通过 `reflect` 读结构体的 `json`/`desc`/`enum`/`min`/`max`/`minlen`/`maxlen`/`pattern`
标签，同时生成给模型看的 JSON Schema 和运行时校验规则。一次定义，两处一致。

**3. 校验失败不返回 error，而是返回 `Result.IsError`**

模型传错参数时，框架把校验错误当作工具结果喂回模型（它会自我纠正），
而不是中断 run。只有框架级失败（取消、预算）才向上抛。

**4. `flow.Node` 是结构体 + `Run` 函数，不是接口**

Go 的接口会让 9 种节点各写一个类型 + 构造函数，样板代码量大。
用一个结构体承载所有节点的公共字段，`Run` 承担差异，`Kind` 决定执行语义。
校验器按 `Kind` 分支检查，可读性几乎无损，代码量减半。

**5. 可选 bool 一律用 `*bool`**

`PIIOptions.Mask bool` 的零值是 `false`，会让「未配置」静默变成「只检测不打码」——
这是我在重构中实际踩到的 bug（安全默认值被零值覆盖）。凡是「零值不安全」的选项都用指针。

**6. 错误一律带 `core.Code`**

22 个稳定错误码，HTTP 层、重试层、调用方都按码分支，不做字符串匹配。
`core.From()` 保证任何路径上抛出的错误都能被归类。

---

## 测试

```
config      11  yaml/json、默认值、env 插值、时长解析、extends by-id 合并、交叉校验
core        14  错误分类、事件总线顺序/隔离/退订、重试、超时归类
expr        14  表达式求值、比较、拼接、内置函数、除零、真值规则
model        9  wire format、429/401 映射、降级链、计费、链去重防环
tool        10  schema 生成、tag 校验、白名单、路径穿越、状态工具、host 白名单
guardrail    9  PII 打码、注入拦截、长度、敏感词、密钥、panic 关闭、链路顺序
memory      11  分段、三种压缩策略、用量记账、快照原子写、长期记忆持久化
runner      10  工具循环、schema 错误回灌、finish、预算、策略拒绝、取消、计费
flow        22  校验规则、线性/分支/并行/map/loop/subflow、重试、onErrorNext、审批、模板、输出快照
runtime     31  防护拦截/打码、快照恢复、工具收窄、追踪文件、声明式 pipeline、choose
server      15  health/发现、run、SSE 顺序、鉴权、错误码、choose 人工通道
mcp          8  JSON-RPC 帧、工具映射、错误传递
skill        7  Markdown 解析、按 agent 注入
eval         3  评分、断言、路径取值
temporal     7  独立 module：workflow/activity、失败传播、resume
```

合计 **195** 个测试（主模块 188 + temporal 7），`-race` 无一数据竞争。

关键用例都是**行为断言**而非实现断言，例如：

- 「input 被 guardrail 拦截时模型一次都不该被调用」
- 「压缩后的历史不能以孤儿 tool 消息开头」
- 「同工具同参数第 4 次调用要被拒绝并喂回提示」
- 「SSE 的 run.start 必须早于 result」
- 「agent 的 tools 列表必须真正收窄模型可见面」
- 「入口节点只能发一条 flow.node.start」
- 「回边走过的流程，回访节点的 visits 必须递增而重查节点保持 1」

---

## 示例

两个完整的业务形态示例，都能在**不需要任何 API key** 的情况下跑起来：

### `examples/trip-flow/` —— 一个完整业务仓库

声明式流程 + 按节点挂载 skill / MCP，自带换交通回边：

```bash
cd examples/trip-flow && go run . -mock -dry-run -serve
# 浏览器打开 http://127.0.0.1:8787/
```

它同时是**库里嵌入引擎**的参考：只注册本地 action、加载配置、提供 chooser，
其余全部写在 YAML 里。详见 [examples/trip-flow/README.md](examples/trip-flow/README.md)。

### `examples/viewer/` —— 流程运行台

一个零依赖的静态页，把流程结构画成图并实时点亮执行路径：

```bash
./examples/viewer/serve.sh trip-flow
```

它能展示的东西只有靠 SSE 事件流才做得出来：节点执行态、分支条件标签、
回边虚线、人工选择的待选面板、每轮次的节点贡献快照。

`examples/viewer/.sim/` 是它的无头检查（不依赖浏览器，用 linkedom 跑真实页面脚本）。

---

## 文档

| 文档 | 内容 |
|---|---|
| [docs/01-quickstart.md](docs/01-quickstart.md) | 从零接入真实 provider |
| [docs/02-configuration.md](docs/02-configuration.md) | 每个配置字段、默认值、组合 |
| [docs/03-architecture.md](docs/03-architecture.md) | 分层、调用链、扩展点、取舍 |
| [docs/04-tools.md](docs/04-tools.md) | 写工具：schema、校验、副作用、测试 |
| [docs/05-flows.md](docs/05-flows.md) | 9 种节点全解 + 编排范式 |
| [docs/06-guardrails.md](docs/06-guardrails.md) | 四阶段防护与调优 |
| [docs/07-memory.md](docs/07-memory.md) | 分段压缩算法、快照、长期记忆 |
| [docs/08-observability.md](docs/08-observability.md) | 事件、追踪、接监控、成本归因 |
| [docs/09-http-api.md](docs/09-http-api.md) | 端点、SSE 协议、错误码 |
| [docs/10-deployment.md](docs/10-deployment.md) | 单二进制部署、容器、容量 |
| [docs/11-extending.md](docs/11-extending.md) | 自定义 Provider/Tool/Guardrail/Store/节点 |
| [docs/12-evaluation.md](docs/12-evaluation.md) | 评测编写与 CI 门禁 |
| [docs/13-troubleshooting.md](docs/13-troubleshooting.md) | 错误码排查手册 |
| [docs/14-migration.md](docs/14-migration.md) | 从 TS 版迁移，含 API 对照表 |
| [docs/15-integration-checklist.md](docs/15-integration-checklist.md) | 上线前的集成检查清单 |
| [docs/architecture-deck.html](docs/architecture-deck.html) | 可直接打开的架构讲解（HTML） |
| [temporal/README.md](temporal/README.md) | 可选：把 flow 跑在 Temporal 上（含为什么不能逐节点映射） |

---

## 兼容性

- Go ≥ 1.21
- 支持 OpenAI 兼容协议的一切网关（Azure OpenAI、vLLM、Ollama、DeepSeek、Moonshot、LiteLLM…）
- 支持 Anthropic Messages API
- 配置格式与 TS 版一致，可共用 `agent-loop.yaml`

## License

MIT
