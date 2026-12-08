# 04 · 工具开发

工具是模型能对世界做的唯一动作。写错工具是 agent 不可靠的最常见根因。

---

## 最小工具

```go
type lookupOrderArgs struct {
	OrderID string `json:"orderId" desc:"订单号，例如 A1001" pattern:"^[A-Z][0-9]{4}$"`
}

func LookupOrder() *tool.Registered {
	return tool.Define(tool.Definition[lookupOrderArgs]{
		Name:        "lookup_order",
		Description: "按订单号查询订单状态、金额与物流单号。订单号形如 A1001。",
		SideEffect:  tool.SideEffectRead,
		Execute: func(ctx *tool.Context, args lookupOrderArgs) (tool.Result, error) {
			order, err := crm.Get(ctx.Ctx, args.OrderID)
			if err != nil {
				return tool.Result{}, err                     // 系统故障 → 抛
			}
			if order == nil {
				return tool.Result{
					Content: "订单 " + args.OrderID + " 不存在",
					IsError: true,                            // 业务失败 → IsError
				}, nil
			}
			return tool.Result{
				Content: fmt.Sprintf("订单 %s：状态=%s，金额=$%.2f，物流=%s",
					order.ID, order.Status, order.TotalUSD, order.Tracking),
				Data: order,                                  // 给程序用，不进上下文
			}, nil
		},
	})
}
```

注册：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
	Config: cfg,
	Tools:  []*tool.Registered{LookupOrder()},
})
```

配置暴露：

```yaml
agents:
  - id: support
    tools: [lookup_order, finish]
    policy:
      allow: [lookup_order, finish]
```

---

## Definition 字段

```go
type Definition[T any] struct {
	Name          string
	Description   string
	Timeout       int64            // 纳秒；0 = 用 policy.timeouts 或默认 60s
	SideEffect    SideEffect
	Tags          []string
	TransformArgs func(*Context, T) (T, error)   // 校验后、执行前的归一化
	Execute       func(*Context, T) (Result, error)
}
```

### Name

- 只允许 `[a-zA-Z0-9_-]`，最多 64 字符。**不能用点号**——OpenAI 和 Anthropic
  的函数名规范都不允许，用了会在请求阶段被拒。
- 建议 `<域>_<动作>`：`crm_lookup_order`、`jira_create_issue`。

### Description

模型决定「要不要调、怎么传参」的唯一依据。

```go
// ✗ 太模糊
Description: "查询数据"

// ✗ 没有边界
Description: "执行 SQL"

// ✓ 用途 + 输入格式 + 何时不该用
Description: "按订单号查询订单状态、金额与物流单号。订单号形如 A1001 或 #A1001。" +
             "只用于电商订单；查询用户账号请用 crm_lookup_user。"
```

经验值：**30–200 字**。低于 30 字模型经常不调，超过 200 字挤占上下文。

### SideEffect

| 值 | 含义 | 用途 |
|---|---|---|
| `SideEffectNone` | 纯计算 / 只读状态 | state 工具 |
| `SideEffectRead` | 只读外部 | 查询 |
| `SideEffectWrite` | 修改外部（可重复） | 更新字段 |
| `SideEffectNetwork` | 发网络请求 | HTTP |
| `SideEffectDestructive` | 不可逆 | **配 requireApproval** |

框架不因它改变行为，但 `/v1/tools` 会暴露给前端，也便于审计。

---

## 参数约束：struct tag

`tool.Define` 从结构体 tag 同时生成 JSON Schema（给模型）和校验规则（运行时）。

| tag | 适用 | Schema 输出 | 校验行为 |
|---|---|---|---|
| `json` | 全部 | 属性名；`omitempty` → 非 required | `-` 跳过 |
| `desc` | 全部 | `description` | — |
| `enum` | string | `enum: [...]` | 值必须在列表内 |
| `min` / `max` | int/float | `minimum`/`maximum` | 范围检查 |
| `minlen` / `maxlen` | string/slice | `minLength`/`maxLength` | 长度检查 |
| `pattern` | string | `pattern` | 正则匹配 |
| `format` | string | `format` | `email`/`url`/`date` |
| `default` | 全部 | `default` | — |

```go
type refundArgs struct {
	OrderID string  `json:"orderId" desc:"订单号" pattern:"^[A-Z][0-9]{4}$"`
	Reason  string  `json:"reason" desc:"退款原因" enum:"damaged,wrong_item,not_received,other"`
	Amount  float64 `json:"amountUsd" desc:"退款金额（美元）" min:"0.01" max:"10000"`
	Note    string  `json:"note,omitempty" desc:"内部备注" maxlen:"500"`
}
```

生成给模型的 schema：

```json
{
  "type": "object",
  "properties": {
    "orderId": { "type": "string", "description": "订单号", "pattern": "^[A-Z][0-9]{4}$" },
    "reason": { "type": "string", "description": "退款原因", "enum": ["damaged","wrong_item","not_received","other"] },
    "amountUsd": { "type": "number", "description": "退款金额（美元）", "minimum": 0.01, "maximum": 10000 },
    "note": { "type": "string", "description": "内部备注", "maxLength": 500 }
  },
  "required": ["orderId", "reason", "amountUsd"]
}
```

**注意 `omitempty` 的语义**：可选字段若保持零值，不参与约束校验。
否则 `offset int \`json:"offset,omitempty" min:"1"\`` 会在模型省略 offset 时误报。

### 未知字段被拒绝

模型传了 schema 外的字段会得到明确错误，而不是被静默丢弃：

```
Invalid arguments for tool "lookup_order":
  - json: unknown field "orderIdD"
Retry with corrected arguments.
```

这是刻意的：让模型知道它写错了字段名。

---

## Result 字段

```go
type Result struct {
	Content string   // 必填。喂回模型，要精简、信息密度高
	Data    any      // 给程序的结构化结果，不进上下文
	IsError bool     // true = 模型知道这次失败了
	StopRun bool     // true = 立即结束 run（finish 用）
	CostUSD float64  // 工具自身产生的费用
}
```

### Content vs Data

```go
// ✗ 把整个响应体塞给模型：几千 token，90% 用不上
return tool.Result{Content: string(fullJSON)}

// ✓ content 只给决策需要的信息；data 给程序用完整数据
return tool.Result{
	Content: fmt.Sprintf("订单 %s：状态=%s，金额=$%.2f", o.ID, o.Status, o.TotalUSD),
	Data:    o,
}
```

建议 `Content` 单次 < 2000 字符。超过会被 `policy.maxOutputChars`
截断（默认 8000），并明确告知模型被截断。

### 错误返回 vs 抛 error

```go
// 可预期的业务失败 → IsError，让模型决策
if !found {
	return tool.Result{Content: "订单不存在", IsError: true}, nil
}

// 不可预期的系统故障 → 抛 error，框架转 IsError 并记录 tool.error 事件
db, err := connect()
if err != nil {
	return tool.Result{}, err
}
```

区别在可观测性：抛 error 会产生 `tool.error` 事件（带错误码），
`IsError` 只是普通结果。**业务失败用 IsError，系统故障用 error。**

---

## Context

```go
type Context struct {
	Ctx       context.Context   // 必须透传给所有下游调用
	RunID     string
	AgentID   string
	Turn      int
	Logger    core.Logger
	Events    *core.EventBus
	State     map[string]any    // run 内共享暂存区
	Config    map[string]any    // config.Custom
	Inputs    map[string]any    // run 的输入
	RequestApproval func(ApprovalRequest) (bool, error)  // nil = 未配置
}
```

### Ctx 必须透传

```go
// ✓ 取消时能真正中断
req, _ := http.NewRequestWithContext(ctx.Ctx, http.MethodGet, url, nil)

// ✗ 用户取消后请求还在跑，白烧钱
req, _ := http.NewRequest(http.MethodGet, url, nil)
```

框架对工具执行有 `core.WithTimeout` 包装，abort 通过这个 context 传递。

### 用 State 省 token

```go
// 第一个工具存
ctx.StateSet("order", order)

// 后续工具取
order, _ := ctx.StateGet("order")
```

内置的 `state_set`/`state_get`/`state_list` 让模型自己也能用。
在 prompt 里引导效果最好：

```
中间结果用 state_set 存起来，不要重复写进对话。
```

### RequestApproval

只在 `runtime.BuildOptions.Approvals` 配置后存在，且工具的 `SideEffectDestructive`
或配置在 `policy.requireApproval` 里时框架会自动调用。

```go
Execute: func(ctx *tool.Context, args refundArgs) (tool.Result, error) {
	if args.AmountUSD > 500 {
		ok, err := ctx.RequestApproval(tool.ApprovalRequest{
			ToolName: "refund_order",
			Args:     map[string]any{"orderId": args.OrderID, "amountUsd": args.AmountUSD},
			Reason:   fmt.Sprintf("退款 $%.2f 超过 $500，需主管确认", args.AmountUSD),
		})
		if err != nil || !ok {
			return tool.Result{Content: "审批未通过，未执行退款", IsError: true}, nil
		}
	}
	// 执行
}
```

---

## TransformArgs

在参数校验**之后**、`Execute` 之前。适合处理模型常见的格式偏差：

```go
TransformArgs: func(ctx *tool.Context, args lookupOrderArgs) (lookupOrderArgs, error) {
	args.OrderID = strings.ToUpper(strings.TrimSpace(args.OrderID))
	args.OrderID = strings.TrimPrefix(args.OrderID, "#")
	args.OrderID = strings.TrimPrefix(args.OrderID, "订单号:")
	return args, nil
},
```

注意 `pattern` 校验发生在 `TransformArgs` **之前**，所以归一化只适合放宽类型、
不适合绕过格式约束。需要先归一化再校验时，把约束写松一点 + 在 transform 里严格检查。

---

## 内置工具

### fs 系列

| 工具 | 说明 | 约束 |
|---|---|---|
| `fs_read` | 读文本，返回带行号 | 路径必须在 workspace root 内；>256KB 需分片 |
| `fs_write` | 写文件（自动建目录） | 同上 |
| `fs_list` | 列目录（可选递归） | 跳过 `node_modules`/`.git`/`dist`/`.agent-loop` |
| `fs_delete` | 删单个文件 | **拒绝删除目录**；路径限制 |

路径逃逸防护在 `builtin.ResolvePath`，`../` 与绝对路径都会被拒（`TOOL_DENIED`）。

```go
toolbuiltin.Options{
	WorkspaceRoot: "/app",
	FS:            toolbuiltin.FSOptions{Root: "/app", MaxBytes: 1 << 20},
	Control:       true,     // finish + ask_human
	Scratchpad:    true,     // state_*
}
```

### `http_request`

**默认不在 bundle 里**——必须显式配置（`Options.HTTP`），并且**强烈建议加 host 白名单**：

```go
HTTP: &toolbuiltin.HTTPOptions{
	AllowHosts: []string{"api.internal", "crm.internal"},
	DenyHosts:  []string{"169.254.169.254"},   // 显式禁掉云元数据
	Timeout:    15 * time.Second,
	MaxChars:   20_000,
	Headers:    map[string]string{"x-from": "agent-loop"},
},
```

空 `AllowHosts` = 允许所有 host。生产环境不要留空。

### state 系列

`state_set` / `state_get` / `state_list`，见上文。

### `finish`

```go
// 模型调用它 = "我做完了，这是结构化结果"
{ summary: string, result: map[string]any, confidence?: float }
```

触发 `StopRun`，`result.Data`（归一化为 JSON 形状后）成为 `RunResult.Structured`。
**这是把 agent 接入业务流程的主要手段**：让模型在最后一步输出结构化 JSON。

提示词写法：

```
完成后必须调用 finish 工具，result 字段格式：
{ "category": "billing|logistics|refund", "urgency": "p0|p1|p2|p3", "entities": {...} }
```

### `ask_human`

模型主动提问。只在配置了 `Approvals` 时可用，否则返回提示让模型自己决策。

---

## 测试工具

工具是纯函数（`args + ctx → result`），测试非常直接：

```go
func TestLookupOrderReturnsErrorForUnknown(t *testing.T) {
	ctx := &tool.Context{
		Ctx:    context.Background(),
		State:  map[string]any{},
		Logger: core.NopLogger{},
	}
	def := LookupOrder()

	out, err := def.Execute(ctx, map[string]any{"orderId": "NOPE"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.IsError {
		t.Error("unknown order must be IsError")
	}
}
```

`def.Execute` 会做完整校验，所以顺带也测了 schema。

---

## 常见陷阱

**1. 工具太多**
模型在 20+ 工具里选择时准确率明显下降。经验：**单个 agent 暴露 ≤ 8 个工具**。
更多就用流程拆分，或做成「一个工具带 `action` 枚举参数」。

**2. Content 太长**
一次返回 20KB 会把上下文挤爆。只给决策必需信息，详情放 `Data`。

**3. 描述里出现具体业务数据**

```go
// ✗ 模型可能把示例当真实数据
Description: "查询订单，例如 A1001 状态是 delivered，金额 $128.5"

// ✓ 只给格式
Description: "按订单号查询订单状态、金额与物流单号。订单号形如 A1001。"
```

**4. 忘记透传 ctx.Ctx** —— 取消/超时失效，费用失控。

**5. 工具名带点号** —— `fs.read` 会被 provider 拒。用 `fs_read`。

**6. 在 Execute 里做权限判断**
权限交给 `policy`。工具只关心「参数合法吗、能执行吗、结果是什么」。

**7. 用 `panic` 报告可预期失败**
只有真正的编程错误才 panic。业务失败用 `IsError`，系统故障用 error。
