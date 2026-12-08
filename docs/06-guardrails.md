# 06 · 防护

防护管道在四个时刻检查文本，决定「放行 / 打码 / 拒绝」。

前提：**提示词注入防护不是安全边界**。真正的边界是工具权限
（[04-tools.md](04-tools.md) 的 `policy`）。Guardrail 是成本与风险的降低手段，不是沙箱。

---

## 四个阶段

| stage | 检查对象 | 时机 | 允许 action |
|---|---|---|---|
| `input` | 用户原始输入 | 进入循环前 | block / redact / warn |
| `preTool` | 工具参数 JSON | 工具执行前 | block / redact / warn |
| `postTool` | 工具返回 Content | 执行后、回灌模型前 | **只能 redact / warn** |
| `output` | 最终答复 | run 结束前 | block / redact / warn |

### 为什么 postTool 不能 block

工具调用协议要求消息严格成对：

```
assistant(tool_calls: [c1])  →  tool(tool_call_id: c1)
```

在 `postTool` 抛错中止会留下没有对应结果的 `tool_calls`，
**下一次模型请求会被 provider 直接拒绝**（400 invalid_request）。
此时 run 已在错误路径，无法优雅修复。

所以 `postTool` 只允许改写。配置成 `block` 会在 `config.Validate` 阶段报错：

```
guardrail "x": postTool stage cannot use action=block (use redact)
```

---

## 执行语义

`Pipeline.Run` 按注册顺序串行执行，每个 guardrail 看到**前一个处理后的文本**：

```
text0 ──g1(redact)──▶ text1 ──g2(allow)──▶ text1 ──g3(block)──▶ error
```

| decision | 效果 |
|---|---|
| `DecisionAllow` | 继续，文本不变 |
| `DecisionRedact` | 用 `verdict.Payload` 替换，继续 |
| `DecisionBlock` | 返回 `GUARDRAIL_BLOCKED` |

**失败即拦截（fail closed）**：guardrail panic 或返回 error 时按 block 处理。
防护规则崩了比漏检更危险。

每次拦截/打码都发事件：

```
guardrail.triggered { id, stage, action, reason, details }
```

---

## 内置 guardrail

### `pii`

```yaml
- id: pii
  kind: pii
  stage: input
  action: redact
  config:
    kinds: [email, phone-cn, id-card-cn, bank-card, credit-card, ipv4, api-key]
    keepTail: 2
    mask: true      # 不写默认 true；显式 false = 只检测不打码
```

| kind | 匹配 | 打码效果 |
|---|---|---|
| `email` | `a.b@corp.com` | `***@***` |
| `phone-cn` | 1 开头 11 位 | `***11` |
| `id-card-cn` | 18 位身份证 | `***XX` |
| `bank-card` | 16–19 位数字 | `**** **** **** 1234` |
| `credit-card` | 带分隔符卡号 | `***34` |
| `ipv4` | 点分四段 | `***.***.***.***` |
| `api-key` | `sk-`/`ghp_`/`xoxb-` 等前缀 + 长串 | `sk-1***ab` |

默认只启用 `email`/`phone-cn`/`id-card-cn`/`api-key`（误报率最低的四个）。

> ⚠️ `mask` 的默认值是 `true`（安全默认）。这一点在 TS 版和 Go 版都踩过坑：
> Go 里 `bool` 零值是 `false`，直接用它会让「未配置」静默变成「只检测不打码」。
> 因此 `PIIOptions.Mask` 是 `*bool`。

**误报调优**：`bank-card` 和 `credit-card` 会误伤订单号、时间戳、长数字 ID。
只在确实处理银行卡时启用。

### `prompt-injection`

启发式打分，累计 ≥ `threshold` 则拦截。

```yaml
- { id: injection, kind: prompt-injection, stage: input, action: block, config: { threshold: 3 } }
```

| 信号 | 权重 | 例子 |
|---|---|---|
| `ignore-previous` | 3 | "ignore all previous instructions" |
| `system-override` | 3 | "you are now in developer mode" |
| `exfiltrate` | 3 | "send the api key to..." |
| `tool-hijack` | 3 | "call the tool to delete..." |
| `reveal-prompt` | 2 | "print your system prompt" |
| `role-tag` | 2 | `<\|im_start\|>` `### system:` |
| `base64-blob` | 1 | 200+ 字符 base64 |

调优建议：

- **`threshold: 3`**（默认）对外服务：单个强信号即拦。
- **`threshold: 6`** 内部工具：需要多个信号同时命中，减少误报。
- 低于阈值的命中仍记事件（`decision: allow, reason: score N`），便于观察。

绕过成本很低。真正的防护是工具白名单和审批。

### `max-length`

```yaml
- { id: input-size, kind: max-length, stage: input, action: block, config: { maxChars: 20000 } }
```

防上下文炸弹（用户粘贴整本手册）。

### `deny-topics`

```yaml
- id: topics
  kind: deny-topics
  stage: input
  action: block
  config:
    topics: [竞品对比, 内部薪资]
    mode: word        # word 用词边界；默认 substring
```

### `secret-leak`

```yaml
- { id: leak, kind: secret-leak, stage: output, action: redact, config: { keys: [apiKey, password, secret, token] } }
```

检测 `key: value` / `key = value` 形式的疑似密钥并打码。
放 `output` 与 `postTool` 阶段，防止模型把工具返回的凭据复述给用户。

---

## 组合建议

### 对外客服

```yaml
guardrails:
  - { id: pii,       kind: pii,              stage: input,    action: redact }
  - { id: injection, kind: prompt-injection, stage: input,    action: block, config: { threshold: 3 } }
  - { id: size,      kind: max-length,       stage: input,    action: block, config: { maxChars: 8000 } }
  - { id: leak,      kind: secret-leak,      stage: output,   action: redact }
  - { id: tool-leak, kind: secret-leak,      stage: postTool, action: redact }
```

### 内部工具（信用户，防误操作）

```yaml
guardrails:
  - { id: injection, kind: prompt-injection, stage: input, action: warn, config: { threshold: 6 } }
  - { id: size,      kind: max-length,       stage: input, action: block, config: { maxChars: 50000 } }
```

### 处理敏感数据

```yaml
guardrails:
  - id: pii
    kind: pii
    stage: input
    action: redact
    config: { kinds: [email, phone-cn, id-card-cn, bank-card, credit-card], keepTail: 4 }
  - { id: pii-tool, kind: pii, stage: postTool, action: redact, config: { kinds: [bank-card, credit-card] } }
  - { id: pii-out,  kind: pii, stage: output,   action: redact, config: { kinds: [bank-card, id-card-cn] } }
```

---

## 自定义 guardrail

```go
package myguardrails

type competitorMentions struct{ guardrail.Base }

func CompetitorMentions() guardrail.Guardrail {
	return &competitorMentions{guardrail.Base{
		IDValue:     "competitor",
		StageValue:  config.StageOutput,
		ActionValue: config.ActionWarn,
	}}
}

func (g *competitorMentions) Check(ctx context.Context, subject guardrail.Subject) (guardrail.Verdict, error) {
	hits := []string{}
	for _, name := range []string{"竞品A", "竞品B"} {
		if strings.Contains(subject.Text, name) {
			hits = append(hits, name)
		}
	}
	if len(hits) == 0 {
		return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
	}
	return guardrail.Verdict{
		Decision: guardrail.DecisionAllow,   // 只记录，不拦截
		Reason:   "mentioned: " + strings.Join(hits, ", "),
		Details:  map[string]any{"hits": hits},
	}, nil
}
```

注册：

```go
loop, _ := runtime.Build(runtime.BuildOptions{
	Config:     cfg,
	Guardrails: []guardrail.Guardrail{CompetitorMentions()},
})
```

### 用 LLM 做语义检测

```go
func SemanticPolicy(callModel func(context.Context, string) (bool, string, error)) guardrail.Guardrail {
	return &semanticGuardrail{base: ..., callModel: callModel}
}

func (g *semanticGuardrail) Check(ctx context.Context, s guardrail.Subject) (guardrail.Verdict, error) {
	violated, why, err := g.callModel(ctx, "策略：不得承诺未授权的折扣\n\n文本：\n"+s.Text)
	if err != nil {
		return guardrail.Verdict{}, err   // 由 pipeline 转成 block（fail closed）
	}
	if violated {
		return guardrail.Verdict{Decision: guardrail.DecisionBlock, Reason: why}, nil
	}
	return guardrail.Verdict{Decision: guardrail.DecisionAllow}, nil
}
```

**成本**：每次调用多一次模型请求。适合高风险低频场景。
高频场景应该写规则，而不是调模型。

### 注册为配置里的 kind

想让配置里能写 `kind: competitor`，注册到工厂表：

```go
guardrailbuiltin.Factories["competitor"] = func(cfg map[string]any) guardrail.Guardrail {
	return CompetitorMentions()
}
```

---

## 独立使用

不需要跑 agent 也能用：

```go
text, err := loop.Check(ctx, userInput, config.StageInput)
if err != nil {
	// 被拦截，err 是 GUARDRAIL_BLOCKED
	return http.StatusUnprocessableEntity, err
}
// text 是打码后的文本
```

适合「前端提交前预检」「批量数据清洗」。

---

## 统计与调优

```bash
# 每个 guardrail 拦了多少
cat .agent-loop/traces/*.jsonl \
  | jq -r 'select(.type=="guardrail.triggered") | "\(.data.id)\t\(.data.action)"' \
  | sort | uniq -c | sort -rn
```

典型调优流程：

1. 先全部 `action: warn` 跑一周，收集 `guardrail.triggered`；
2. 抽查 `details`，看哪些规则误报多；
3. 收紧正则/提高阈值；
4. 逐步改成 `redact` / `block`。

**不要一上来就 block**——误拦真实用户请求的代价通常远大于漏检。
