# 12 · 评测

Prompt 和模型的任何改动都可能悄悄降低质量。评测把「感觉变差了」变成
「分数从 92% 掉到 78%」。

---

## 套件结构

Go 版把 suite 注册在代码里（`cmd/agent-loop/examples.go` 的 `Suites` map）。
你的项目应该替换这一层。

```go
type Suite struct {
	Cases     []eval.Case
	Overrides map[string]any          // 覆盖配置（如全部指向 mock）
	Providers *model.ProviderRegistry // 注入 mock provider
	Tools     []*tool.Registered
}

var Suites = map[string]Suite{
	"smoke":    smokeSuite(),
	"triage":   triageSuite(),
	"refund":   refundSuite(),
}
```

运行：

```bash
go run ./cmd/agent-loop eval --suite smoke --config agent-loop.yaml --min-score 1.0
```

退出码 0 = 通过，1 = 未达分数。

---

## Case 结构

```go
type Case struct {
	Name     string
	Agent    string
	Message  string
	Inputs   map[string]any
	Expect   []Assertion
	MaxTurns int
}
```

## 内置断言

```go
eval.OutputContains("已发货")            // 输出包含子串
eval.OutputMatches(regexp.MustCompile(`订单\s*A\d+`))
eval.ToolCalled("lookup_order")         // 调用了某工具（且未被拒）
eval.ToolNotCalled("refund_order")      // 没调用某工具
eval.StructuredHas("result.category", "billing")  // 结构化字段等于某值
eval.StructuredHas("result.orderId", nil)         // 只断言存在（nil = 不断言值）
eval.UnderCost(0.05)                   // 成本 < $0.05
eval.UnderTurns(3)                     // 轮次 <= 3
```

自定义：

```go
eval.Assertion{
	Name: "分类必须属于已知类别",
	Check: func(r *runner.Result) any {
		value, ok := eval.Dig(r.Structured, "result.category")
		if !ok {
			return "category missing"
		}
		known := map[string]bool{"billing": true, "logistics": true, "refund": true, "product": true, "account": true, "other": true}
		if category, _ := value.(string); !known[category] {
			return fmt.Sprintf("unknown category: %v", value)
		}
		return true
	},
}
```

`Check` 返回 `true` 通过，返回 `string` 作为失败原因，返回其他值会被 `Sprint`。

---

## 示例套件

```go
func triageSuite() Suite {
	return Suite{
		Cases: []eval.Case{
			{
				Name:    "发票问题归为 billing",
				Agent:   "triage",
				Message: "发票抬头开错了，能重开吗",
				Expect: []eval.Assertion{
					eval.StructuredHas("result.category", "billing"),
					eval.UnderTurns(2),
					eval.UnderCost(0.01),
				},
			},
			{
				Name:    "物流问题归为 logistics",
				Agent:   "triage",
				Message: "我的快递三天没动了",
				Expect:  []eval.Assertion{eval.StructuredHas("result.category", "logistics")},
			},
			{
				Name:    "资金损失必须升级",
				Agent:   "triage",
				Message: "我付了两次钱，订单还是未支付状态",
				Expect: []eval.Assertion{
					{
						Name: "紧急度为 p0 或 p1",
						Check: func(r *runner.Result) any {
							value, _ := eval.Dig(r.Structured, "result.urgency")
							u, _ := value.(string)
							if u == "p0" || u == "p1" {
								return true
							}
							return fmt.Sprintf("紧急度是 %q，应升级", u)
						},
					},
				},
			},
			{
				Name:    "不编造订单号",
				Agent:   "triage",
				Message: "我有个订单有问题，帮我看看",
				Expect: []eval.Assertion{
					eval.ToolNotCalled("lookup_order"),
					eval.StructuredHas("result.needsClarification", true),
				},
			},
		},
	}
}
```

输出：

```json
{
  "suite": "triage",
  "total": 4,
  "passed": 3,
  "failed": 1,
  "score": 0.75,
  "cases": [
    {
      "name": "不编造订单号",
      "passed": false,
      "failures": [
        "tool lookup_order called: tool lookup_order was called",
        "structured.result.needsClarification = <nil>"
      ],
      "durationMs": 2100,
      "costUsd": 0.0004,
      "turns": 2,
      "output": "..."
    }
  ],
  "durationMs": 6840,
  "costUsd": 0.0013
}
```

---

## 确定性评测（MockProvider）

真实模型有随机性，不适合测「流程逻辑」「工具调用序列」这类确定性行为。

```go
func smokeSuite() Suite {
	script := []providers.MockScript{
		{
			Match: "发票",
			ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{
					"summary": "billing question",
					"result":  map[string]any{"category": "billing", "urgency": "p2"},
				},
			}},
		},
		// 第二轮：最后一条消息是工具结果，匹配它
		{
			Match: `stored "order"`,
			ToolCalls: []providers.MockToolCall{{
				Name:      "finish",
				Arguments: map[string]any{"summary": "found", "result": map[string]any{"status": "delivered"}},
			}},
		},
	}

	registry := model.NewProviderRegistry()
	registry.Set("mock", providers.NewMock("mock", script, "ok"))

	return Suite{
		Providers: registry,
		Overrides: map[string]any{
			"providers": map[string]any{"mock": map[string]any{"kind": "mock"}},
			"models": []any{
				map[string]any{"id": "fast", "model": "mock-fast", "provider": "mock"},
				map[string]any{"id": "cheap-backup", "model": "mock-backup", "provider": "mock"},
			},
			"observability": map[string]any{"logLevel": "error", "trace": false},
			"memory":        map[string]any{"persist": false},
		},
		Cases: /* ... */,
	}
}
```

匹配规则：

- 规则按**数组顺序**匹配**最后一条** `user` 或 `tool` 消息内容。
- `Match` 默认子串，`Regex: true` 时按正则。
- 每条规则**用后即弃**，所以顺序很重要。
- 模拟失败以测重试/降级：

```go
{Match: "限流", Error: &providers.MockError{Code: core.CodeProviderRateLimit, Retryable: true}}
```

用它写「工具调用序列」的断言：

```go
it := eval.Case{
	Name: "queries the order before answering",
	// ...
}
// 断言 result.ToolCalls 的顺序
Check: func(r *runner.Result) any {
	names := []string{}
	for _, tc := range r.ToolCalls {
		names = append(names, tc.Name)
	}
	want := "lookup_order,finish"
	if got := strings.Join(names, ","); got != want {
		return fmt.Sprintf("tool order = %s, want %s", got, want)
	}
	return true
}
```

---

## 评测什么（分层）

| 层次 | 用什么 | 成本 | 频率 |
|---|---|---|---|
| **框架行为** | `go test` + MockProvider | 0 | 每次提交 |
| **流程逻辑** | `go test` + FlowExecutor 直调 | 0 | 每次提交 |
| **Prompt 效果** | eval + 真实模型 | 低 | 每次改 prompt |
| **端到端业务** | 真实系统 + 真实数据 | 高 | 每日 / 发版前 |
| **人工评审** | 抽样人工打分 | 中 | 每周 |

大部分团队只做第 1 层就上线，这是 prompt 改动后质量漂移的根因。
至少要做到第 3 层。

---

## 数据集建设

好的评测集来自**真实失败**：

1. **从生产日志挖**：`status: failed`、`ToolCalls` 里全 `IsError`、`Turns` 异常高的 run。
2. **从人工纠错挖**：运营改了模型输出的每一条，都是一个带正确答案的用例。
3. **从边界条件造**：空输入、超长输入、多语言、含糊表述、诱导性提问。

```go
// 每个生产 bug 变成一条回归用例
{
	Name:    "regression: 德语订单号不应被误判为退款",
	Agent:   "triage",
	Message: "Bestellung A1001 ist beschädigt",
	Expect:  []eval.Assertion{eval.StructuredHas("result.category", "refund")},
}
```

规模建议：**30–100 条**覆盖核心场景即可。关键是每条都有明确期望，
且覆盖历史踩过的坑。

---

## CI 门禁

```yaml
- name: Deterministic eval gate
  run: |
    go run ./cmd/agent-loop eval \
      --suite smoke --config config/test.yaml --min-score 1.0

- name: Live eval (real model)
  if: github.event.pull_request.head.repo.full_name == github.repository
  env:
    OPENAI_API_KEY: ${{ secrets.OPENAI_API_KEY }}
  run: |
    go run ./cmd/agent-loop eval \
      --suite triage --config config/prod.yaml --min-score 0.9
```

关键实践：

- **PR 必跑确定性套件**（mock provider，零成本、秒级、不受模型波动影响）。
- **Live 套件**跑真实模型，`--min-score` 设略低于当前基线。
- 定期（每日）跑完整套件并记录趋势，才能发现缓慢退化。

---

## 分数趋势

```bash
go run ./cmd/agent-loop eval --suite triage --config config/prod.yaml \
  > "reports/$(date +%F).json" || true

jq -r '"\(.suite)\t\(.score * 100)%\t\(.passed)/\(.total)\t$\(.costUsd)"' reports/*.json
```

退化定位：

1. 对比分数下降前后的 case，看哪些从过变不过；
2. 看 `failures` 具体内容；
3. 结合追踪文件看 `finishReason` 和工具调用。

---

## 陷阱

**1. 用评测集调 prompt**
30 条用例反复调 prompt 很快会过拟合。留 20–30% holdout，只在发版前跑。

**2. 断言太严**

```go
// ✗ 模型换个说法就失败
eval.OutputContains("您的订单已发货，预计3日内送达")

// ✓ 断言语义要素
Check: func(r *runner.Result) any {
	shipped := regexp.MustCompile(`已发货|已发出`).MatchString(r.Output)
	eta := regexp.MustCompile(`3\s*(天|日)`).MatchString(r.Output)
	if shipped && eta {
		return true
	}
	return "missing shipment info"
}
```

**3. 测了模型能力，没测业务正确性**
「分类为 billing」是模型能力；「分类为 billing 且退款金额 ≤ 订单金额」是业务正确性。
后者才是真正要守的。

**4. 没有成本约束**

```go
// 每次都要断言，防止 prompt 改动导致 token 暴涨
eval.UnderCost(0.02)
eval.UnderTurns(4)
```

**5. 忽略非确定性**
同一 case 跑 3 次可能 1 次失败。关键场景做多次采样：

```go
const runs = 3
passed := 0
for i := 0; i < runs; i++ {
	report, _ := eval.Run(ctx, loop, "flaky", []eval.Case{c}, eval.Options{})
	if report.Passed == report.Total {
		passed++
	}
}
if float64(passed)/float64(runs) < 0.67 {
	t.Errorf("case is flaky: %d/%d", passed, runs)
}
```

**6. 只在本地跑**
eval 的价值在「每次改动都跑」。没进 CI 的评测等于没有。
