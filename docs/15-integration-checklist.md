# 15 · 接入检查表

接入顺序与每步验收标准。建议按序做，每步独立验证。

---

## 阶段 0：跑通框架

```bash
go build ./...
go test ./...              # 期望 11 个包全 ok
go test -race ./...        # 期望无 DATA RACE

# 例配置的 Go action 属于 trip-flow 自己的 module，必须进目录跑
cd examples/trip-flow && go run . -mock -dry-run -choices "train,confirm,hotel-a" && cd ../..

go run ./cmd/agent-loop eval --suite smoke
```

**验收**：全部成功，eval `score: 1`。
失败先看 [13-troubleshooting.md](13-troubleshooting.md)，不要在环境问题上叠加业务问题。

---

## 阶段 1：接入模型

`agent-loop.yaml`：

```yaml
version: 1
providers:
  <your-provider>:
    kind: openai
    baseUrl: <...>
    apiKeyEnv: <ENV_NAME>
models:
  - id: main
    model: <upstream-model-id>
    provider: <your-provider>
    pricing: { inputPerMTok: X, outputPerMTok: Y }
agents:
  - id: probe
    model: main
    systemPrompt: 你是一个测试助手。用一句话回答。
    tools: [finish]
```

```bash
export <ENV_NAME>=...
go run ./cmd/agent-loop validate --config agent-loop.yaml
go run ./cmd/agent-loop run --agent probe --message "说一句话证明你活着" --json
```

**验收**：

- [ ] `validate` 通过
- [ ] `run` 返回 `"status": "completed"` 且 `output` 非空
- [ ] `usage.inputTokens > 0`（证明真调了模型）
- [ ] `costUsd > 0`（证明 `pricing` 生效）

---

## 阶段 2：接入第一个业务工具

选一个**只读**、**幂等**、**返回数据量可控**的接口。不要从写操作开始。

```go
type lookupTicketArgs struct {
	TicketID string `json:"ticketId" desc:"工单号，例如 T-2024-001" pattern:"^T-\\d{4}-\\d{3}$"`
}

func LookupTicket() *tool.Registered {
	return tool.Define(tool.Definition[lookupTicketArgs]{
		Name:        "lookup_ticket",
		Description: "按工单号查询工单详情（状态、负责人、最后更新时间）。工单号形如 T-2024-001。",
		SideEffect:  tool.SideEffectRead,
		Timeout:     int64(10 * time.Second),
		Execute: func(ctx *tool.Context, args lookupTicketArgs) (tool.Result, error) {
			base, _ := ctx.Config["ticketApiBase"].(string)
			req, _ := http.NewRequestWithContext(ctx.Ctx, http.MethodGet,
				base+"/tickets/"+url.PathEscape(args.TicketID), nil)
			req.Header.Set("authorization", "Bearer "+os.Getenv("TICKET_TOKEN"))

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return tool.Result{}, err
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusNotFound {
				return tool.Result{Content: "工单 " + args.TicketID + " 不存在", IsError: true}, nil
			}
			if resp.StatusCode != http.StatusOK {
				return tool.Result{Content: fmt.Sprintf("查询失败 HTTP %d", resp.StatusCode), IsError: true}, nil
			}

			var t Ticket
			if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
				return tool.Result{}, err
			}
			return tool.Result{
				// content 只给决策必需信息
				Content: fmt.Sprintf("工单 %s：状态=%s，负责人=%s，更新于 %s",
					t.ID, t.Status, orDefault(t.Assignee, "未分配"), t.UpdatedAt),
				Data: t,
			}, nil
		},
	})
}
```

```yaml
agents:
  - id: support
    model: main
    systemPromptFile: prompts/support.md
    tools: [lookup_ticket, finish]
    policy:
      allow: [lookup_ticket, finish]
    budget:
      maxTurns: 5
      maxCostUsd: 0.1

custom:
  ticketApiBase: https://tickets.internal/api
```

**验收**：

- [ ] 模型成功调用：`result.ToolCalls[0].Name == "lookup_ticket"`
- [ ] 结果正确：`IsError == false`
- [ ] 模型基于结果给出答复（`Turns == 2`）
- [ ] 传不存在的 id，模型能正确说「不存在」而不是编造

这一步最容易踩的坑：模型不调用工具。看 [§5](13-troubleshooting.md)。

---

## 阶段 3：结构化输出

把「解析自然语言」换成「模型输出 JSON」。

```yaml
agents:
  - id: support
    systemPromptFile: prompts/support.md
    tools: [lookup_ticket, finish]     # 注意包含 finish
    policy: { allow: [lookup_ticket, finish] }
```

`prompts/support.md` 必须明确要求：

```markdown
完成后调用 finish 工具，result 格式：
{
  "action": "answer" | "escalate" | "need_info",
  "reply": "给用户的回复文本",
  "ticketStatus": "工单当前状态",
  "confidence": 0..1
}
```

```go
output, _ := result.Structured.(map[string]any)
payload, ok := output["result"].(map[string]any)
if !ok {
	metrics.Inc("missing_structured_output")
	return nil, fmt.Errorf("agent did not return structured output: %q", result.Output)
}
action, _ := payload["action"].(string)
```

**验收**：

- [ ] 连续 10 次调用都能拿到 `Structured`
- [ ] 字段类型稳定（不会有时字符串有时对象）
- [ ] 枚举字段没有意外取值
- [ ] 「没拿到 Structured」计入监控指标

---

## 阶段 4：防护与预算

```yaml
guardrails:
  - { id: pii,  kind: pii,  stage: input, action: redact }
  - { id: inj,  kind: prompt-injection, stage: input, action: block }
  - { id: size, kind: max-length, stage: input, action: block, config: { maxChars: 20000 } }

agents:
  - id: support
    budget:
      maxTurns: 6
      maxToolCalls: 15
      maxCostUsd: 0.15
      maxWallClock: 60s
```

```bash
# 验证防护真的生效
go run ./cmd/agent-loop run --agent support \
  --message "我的手机 13900001111，查工单 T-2024-001" --verbose
# 追踪里 model.request 之前的输入应是打码后的
```

**验收**：

- [ ] 输入 PII 被替换（看 `guardrail.triggered` 事件）
- [ ] 注入文本被拦截（`status: failed`, `error.code: GUARDRAIL_BLOCKED`）
- [ ] 超长输入被拒绝
- [ ] 故意让模型多轮调用，能撞到 `BUDGET_EXCEEDED` 而不是无限跑

---

## 阶段 5：可观测性

```yaml
observability:
  logLevel: info
  jsonLogs: true
  trace: true
  traceDir: /var/log/agent-loop/traces
  redactKeys: [apiKey, authorization, password, token, secret, cookie]
```

接监控：

```go
listener := func(ev core.Event) {
	switch ev.Type {
	case core.EventRunFinish:
		runs.WithLabelValues(fmt.Sprint(ev.Data["agentId"]), fmt.Sprint(ev.Data["status"])).Inc()
		if c, ok := ev.Data["costUsd"].(float64); ok {
			cost.Add(c)
		}
	case core.EventRunError:
		logger.Error("agent run failed", map[string]any{"runId": ev.RunID, "data": ev.Data})
	}
}

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Listeners: []core.Listener{listener}})
```

**验收**：

- [ ] 追踪目录有 JSONL，`jq` 能解析
- [ ] 日志里无明文密钥（`grep -ri 'sk-' logs/` 应为空）
- [ ] 一次失败 run 能在监控里看到
- [ ] 成本指标能按 agent 聚合

---

## 阶段 6：测试与评测

**A. 框架层（`go test` + mock，零成本，每次提交）**

```go
func TestSupportLooksUpTicketFirst(t *testing.T) {
	h := internaltest.New(t, internaltest.Options{
		Tools:     []*tool.Registered{LookupTicket()},
		ToolNames: []string{"lookup_ticket", "finish"},
		Script: []providers.MockScript{
			{Match: "查工单", ToolCalls: []providers.MockToolCall{{
				Name: "lookup_ticket", Arguments: map[string]any{"ticketId": "T-2024-001"},
			}}},
			{Match: "状态=open", ToolCalls: []providers.MockToolCall{{
				Name: "finish",
				Arguments: map[string]any{"summary": "found", "result": map[string]any{"action": "answer"}},
			}}},
		},
	})

	res, err := h.Loop.Run(context.Background(), "tester",
		runner.Input{Message: "查工单 T-2024-001"}, runtime.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}

	names := []string{}
	for _, tc := range res.ToolCalls {
		names = append(names, tc.Name)
	}
	if got := strings.Join(names, ","); got != "lookup_ticket,finish" {
		t.Errorf("tool order = %s", got)
	}
}
```

**B. 效果层（eval + 真实模型，改 prompt 时跑）**

```go
var SupportSuite = eval.Case{
	Name:    "不存在的工单不编造",
	Agent:   "support",
	Message: "查一下工单 T-9999",
	Expect: []eval.Assertion{eval.OutputMatches(regexp.MustCompile(`不存在|没找到|查不到`))},
}
```

**验收**：

- [ ] `go test -race ./...` 全绿
- [ ] eval 在 CI 里作为门禁
- [ ] 至少 20 条 eval 覆盖核心场景与历史 bug

---

## 阶段 7：服务化与上线

```bash
go build -trimpath -ldflags="-s -w" -o agent-loop ./cmd/agent-loop
./agent-loop validate --config config/prod.yaml
./agent-loop serve --config config/prod.yaml --port 8787
```

完整上线检查表见 [10-deployment.md](10-deployment.md) 末尾。

---

## 接入一个 flow 的最小路径

1. **画节点图**：哪些步骤是 LLM 判断、哪些是确定性逻辑、哪里需要人审。
2. **写 transform + tool 节点**（不花 token 的部分）先跑通。
3. **逐个加 agent 节点**，每个单独用 `loop.Run` 验证 prompt。
4. **串起来**，用 `RunFlow` 跑，检查 `result.Trace`。
5. **加 `OnErrorNext`** 做降级路径。
6. **加 `ApprovalNode`** 在副作用之前。
7. **写 eval** 覆盖关键分支。

参考 `cmd/agent-loop/examples.go` 的 `SupportTriageFlow()`。

---

## 常见接入顺序错误

| 错误 | 后果 | 正确做法 |
|---|---|---|
| 先接写操作工具 | 模型误操作真实数据 | 先接只读工具 |
| 先写复杂 prompt | 不知道是 prompt 问题还是工具问题 | 先让工具调用成功率 100% |
| 一开始就上多步骤流程 | 排查困难 | 先单 agent 跑通再编排 |
| 不做结构化输出 | 解析自然语言，脆弱 | 用 `finish` 返回 JSON |
| 不设预算 | 上线第一天账单失控 | 每个 agent 都设 `maxCostUsd` |
| 防护最后才加 | 数据泄露风险 | 阶段 4 就加 |
| 只写单元测试 | prompt 改动没回归保护 | 加 eval 套件 |
| 不给 run 打 Meta | 无法按业务归因成本 | 用 `Meta` 传租户/功能 |
| 忘了 `go test -race` | 并发 bug 上线才暴露 | CI 必跑 |

---

## 时间预期（单人）

| 阶段 | 工作量 |
|---|---|
| 0 跑通框架 | 15 分钟 |
| 1 接入模型 | 1 小时（含网络/密钥排查） |
| 2 第一个工具 | 2–4 小时（工具本身 + prompt 调优） |
| 3 结构化输出 | 1–2 小时 |
| 4 防护与预算 | 1 小时 |
| 5 可观测 | 2 小时（含接监控） |
| 6 测试与评测 | 4–8 小时（取决于用例数量） |
| 7 服务化 | 1–2 小时（Go 单二进制省了很多） |

**第一个业务场景走完全流程约 2 天**。之后主要是复用：加工具、加 agent 配置、
加 flow，通常几小时。Go 版省掉了 TS 版的构建/部署复杂度，阶段 7 尤其快。
