# trip-flow

一个**完整业务仓库**的形态：声明式流程 + 按节点挂载 skill / MCP。

```text
analyze(skill) → route(高德 MCP) → 选交通 → 订票 → 确认车次 → 查酒店(美团 MCP) → 选酒店
                       ↑              │                 │                          │
                       │              └─── 换一个车次 ───┘                          │
                       └────────────────── 不满意，重新选交通 ──────────────────────┘
```

两条回边都**不重查路线、不重查酒店**——这是流程图的形状决定的，不是代码里的特判。

## 三种能力的定位

配置里分开写，因为它们接在引擎的不同层：

| | 是什么 | 接在哪 | 效果 |
|---|---|---|---|
| `skills` | 提示词文档 | `systemPrompt` | 改变模型**怎么想** |
| `mcp.servers` | JSON-RPC 服务 | `tool.Registry` | 模型**能调用** |
| `kind: go` | 本地函数 | `flow.RegisterAction` | MCP 覆盖不了的逻辑 |

**把 skill 当 tool 会让"技能"里藏代码；把 MCP 当 prompt 则完全无效。**

## 跑起来

### 离线（不需要任何 key）

```bash
cd examples/trip-flow
go run . -mock -dry-run -input '{"origin":"深圳","destination":"北京"}' -choices "train,confirm,hotel-a"
```

`-choices` 是**按顺序回答每个 choose 节点**，不是按交通方式。这条流程有 3 个选择点：
选交通 → 确认车次 → 选酒店，所以必须给 3 个答案。少给会在中途报
`"hotel-a" is not one of the 2 presented options`。

确认车次选 `change` 会走换车次回边，因此那条路径要 5 个答案：

```bash
go run . -mock -dry-run -input '{"origin":"深圳","destination":"北京"}' \
  -choices "train,change,plane,confirm,hotel-b"
```

观察 trace 里的 `visits`：

```text
pick_transport     visits=2   ← 换车次，重选了
book               visits=2   ← 重新订票
book_delay         visits=2
confirm_ticket     visits=2
check_rebook       visits=2
route              visits=1   ← 没重查路线
hotel_search       visits=1   ← 没重查酒店
```

从酒店页反悔（选 `__rechoose_transport__`）会走另一条回边，同样只回到选交通：

```bash
go run . -mock -dry-run -input '{"origin":"深圳","destination":"北京"}' \
  -choices "train,confirm,__rechoose_transport__,plane,confirm,hotel-a"
```

### 图形界面

```bash
go run . -mock -dry-run -serve          # 默认 127.0.0.1:8787
```

浏览器打开 `http://127.0.0.1:8787/` 能看到流程图并逐个点击选择。图会把
执行路径实时点亮、走过的边着色、回边保持虚线；节点右上角的 `×N` 是访问次数。

页面默认只监听本机。要从另一台机器打开：

```bash
go run . -mock -dry-run -serve -host 0.0.0.0
```

⚠️ 那会把**没有鉴权的 API** 暴露到局域网，只在可信网络里这么做。

### 真实运行

```bash
export OPENAI_API_KEY=...
export AMAP_API_KEY=...        # 高德
export MEITUAN_TOKEN=...       # 美团

go run . -dry-run=false -input '{"origin":"深圳","destination":"北京"}'
```

真实运行时不再用 `-choices`，选择从终端/页面走。MCP server 启动失败会**直接中止**，
不会静默降级成"没查到方案"。

## 文件

```text
trip-flow/
├── go.mod                     独立 module，依赖引擎（本地用 replace）
├── main.go                    只做：注册 action、加载配置、提供 chooser、起服务
├── config/
│   ├── trip-planner.yaml      真实配置：MCP + skill + 流程
│   └── trip-planner.mock.yaml 离线配置：去掉 MCP，其余一致
├── skills/
│   └── requirement-analysis/SKILL.md
└── actions/
    └── actions.go             订票、查酒店、随机耗时（MCP 没有的能力）
```

`main.go` 里刻意没有任何流程逻辑：什么时候查、什么时候等人、什么时候回头，
全部在 `config/trip-planner*.yaml` 里。

## 关键配置片段

**MCP 工具白名单**：一个 agent 只看见它需要的接口。

```yaml
mcp:
  servers:
    - name: amap
      tools: [geo, direction_transit, direction_driving]   # 不是全部 20 个
```

**按 agent 挂载 skill**：需求分析的方法论不该污染其他 agent。

```yaml
agents:
  - id: assessor
    skills: [requirement-analysis]     # 只有它看见
    tools: [finish]                    # 且不需要任何 MCP 工具

  - id: router
    tools: [amap_geo, amap_direction_transit, finish]   # 只看得见高德
```

**节点级模型覆盖**：同一个 agent，不同节点用不同模型。

```yaml
- id: analyze
  kind: agent
  agent: assessor
  model: cheap        # 只做拆解，用便宜模型
```

**人工选择点**：`kind: choose` 会阻塞流程，等前端点选。

```yaml
- id: pick_transport
  kind: choose
  question: "去 ${input.destination}，选哪种交通？"
  options: 'default(outputs.route.options, [{"value":"train","label":"高铁"}])'
  save: transport          # 结果写进 state.transport，后续节点和分支用它
```

## 三个必须知道的约束

**① 计数器类状态要在流程早期初始化。**
回边判断 `state.transportCount < 3` 时，如果 `transportCount` 从未赋值，
它是 `null`，`null < 3` 为 `false`，会直接走 escalate 分支。
配置里用 `seed_state` 节点显式初始化。

**② skill 的 `path` 相对配置文件所在目录。**
`config/trip-planner.yaml` 里的 `path: ../skills/...` 是相对 `config/` 的。

**③ `-choices` 的数量由选择点数量决定，不由业务步数决定。**
多一个回边就等于多几个选择点。给错了会在报错信息里列出当前节点的真实选项，
照着改即可。

## 作为独立仓库使用时

本目录的 `go.mod` 用 `replace` 指向本地引擎：

```go
replace github.com/enterprise/agentloop => ../..
```

拆到真实仓库时删掉这行，改成版本号（宿主换成你自己的 module path）：

```go
require github.com/your-org/agent-loop v0.1.0
```

**注意**：本仓库的 module path 是 `github.com/enterprise/agentloop`，
每次发版需要给 tag。在它正式发布前，外部仓库只能靠 `replace` 引用：

```go
replace github.com/enterprise/agentloop => ../..   // 指向本地 checkout
```
