# 07 · 记忆与上下文

LLM 的上下文窗口是硬约束。多轮工具调用会迅速堆积消息：
一次订单查询产生 `user → assistant(tool_calls) → tool(2KB) → assistant` 四条。
十轮之后就是 20+ 条、上万 token。

本项目分三层处理：

```
memory.Conversation（消息与用量）
     │  超过阈值
     ▼
memory.Compact（分段压缩，丢旧的留新的）
     │  每次 run 结束
     ▼
memory.RunStore（快照持久化，支持 Resume）
     │  跨 run 复用
     ▼
memory.LongTermStore（长期记忆，按需检索注入）
```

---

## 为什么按「段」压缩

工具调用协议要求严格成对：

```
user:      查一下订单 A1001
assistant: tool_calls=[{id: c1, name: lookup_order}]
tool:      {id: c1, content: "{...}"}          ← 必须紧跟
assistant: 你的订单已发货
```

按「消息」裁剪容易产生：

```
tool:      {id: c1, content: "..."}            ← 孤儿！provider 直接 400
assistant: 你的订单已发货
```

所以最小裁剪单位是**段（Segment）**：

```go
type Segment struct {
	Messages []model.Message   // 从 user 开始，含后续 assistant + tool 结果
	Tokens   int
}
```

`memory.ToSegments` 保证：每段以 `user` 开头，`assistant.ToolCalls` 与其
`tool` 结果永远在同一段内。

> 这条约束有专门的测试：`TestCompactionDropsWholeSegmentsOnly` 断言压缩后的历史
> 不以孤儿 tool 消息开头。TS 版也有同样的用例。

---

## 三种策略

### `sliding-window` — 只留最近 N 轮

```yaml
memory:
  strategy: sliding-window
  keepLastTurns: 8
```

最省，丢弃 8 轮之前全部内容，**不插入任何提示**。
适合：无状态问答、每次请求独立。
风险：模型不知道上下文被截断，可能重复问已回答过的问题。

### `token-budget` — 装到阈值为止（默认）

```yaml
memory:
  strategy: token-budget
  keepLastTurns: 8
  compactAfterTokens: 24000
```

从最新段往前累加，直到超过阈值。丢弃部分用一行事实性提示替代：

```
[3 earlier exchanges omitted to stay within the context budget]
```

零额外模型调用，模型知道发生了什么。**推荐作为默认**。

### `summary` — 摘要后注入

```yaml
memory:
  strategy: summary
  keepLastTurns: 4
  compactAfterTokens: 16000
```

丢弃部分先让模型摘要，再作为一条 `user` 消息插回：

```
[Context compacted — earlier conversation summarised]
用户询问了订单 A1001 的物流状态（已发货，运单 SF123）。
要求退款，原因是破损。已确认金额 $128.5，待主管审批。
```

信息密度最高，但**需要额外一次模型调用**。

注入 summarizer：

```go
conv := memory.NewConversation(memory.ConversationOptions{
	SystemPrompt: prompt,
	Compaction: memory.CompactOptions{
		Strategy:      config.StrategySummary,
		KeepLastTurns: 4,
		MaxTokens:     16_000,
		Summarize: func(ctx context.Context, dropped []model.Message) (string, error) {
			res, err := router.Complete(model.Request{
				Model: fastModel,
				Messages: []model.Message{
					{Role: model.RoleSystem, Content: "把以下对话压缩成要点，保留事实、数字、决定。不要评论。"},
					{Role: model.RoleUser, Content: mustJSON(dropped)},
				},
			}, model.RouteOptions{Ctx: ctx, Retry: core.RetryPolicy{Attempts: 2}})
			if err != nil {
				return "", err
			}
			return res.Response.Content, nil
		},
	},
})
```

注意 `runtime.Loop` 默认不注入 summarizer（它没有直接持有 router 的权限边界），
需要在自定义 runner 或扩展后提供。

---

## 触发时机

每轮开始前检查（`Conversation.MaybeCompact(false)`）：
估算值超过 `CompactAfterTokens` 就压。

估算用 `model.EstimateTokens`：

```go
// ASCII 约 4 字符/token；非 ASCII（CJK）约 1 字符/token
func EstimateTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 { ascii++ } else { other++ }
	}
	return (ascii+3)/4 + other
}
```

比纯 `len/4` 准确得多——中文场景差 3–4 倍。
真实 token 数由 provider 返回并记账，估算只用于「是否该压」的决策。

强制压缩：

```go
conv.MaybeCompact(true)
```

---

## 用量与成本

```go
conv.RecordUsage(resp.Usage, costUSD)

conv.Usage()    // model.Usage{InputTokens, OutputTokens, CacheReadTokens, TotalTokens}
conv.CostUSD()  // 累计美元
```

这些数字进入 `RunResult` 和快照，也是 `Budget` 的数据源。

**注意**：`InputTokens` 是累加的（每轮都重发全部历史），
所以 10 轮对话的 `InputTokens` 近似平方级增长。这是 LLM 应用的固有成本结构，
压缩的价值就在这里。

---

## 快照与恢复

每次 run 结束（成功或失败）都写快照：

```json
{
  "version": 1,
  "runId": "run_abc123",
  "agentId": "support",
  "status": "completed",
  "createdAt": "2024-05-20T10:00:00Z",
  "updatedAt": "2024-05-20T10:00:12Z",
  "messages": [ ... 完整历史 ... ],
  "turns": 3,
  "usage": { "inputTokens": 4200, "outputTokens": 380, "totalTokens": 4580 },
  "costUsd": 0.0023,
  "state": { "outcome": "..." },
  "result": { ... },
  "meta": { "tenant": "acme", "ticketId": "T-1" }
}
```

位置：`memory.dir`（默认 `.agent-loop/runs/<runId>.json`）。
写入是原子的（tmp + rename），不会读到半截文件。

### 恢复

```go
result, err := loop.Resume(ctx, "run_abc123", runner.Input{Message: "继续"}, runtime.RunOptions{})
```

行为：

1. 读取快照；
2. 取最后一条 `user` 消息（或传入的 `Message`）作为新输入；
3. 用**同一个 runID** 重新执行循环。

注意：`Resume` 是「带着历史重新问一次」，不是「从中断的工具调用继续」。
适合「人工审阅后追加指令」「让 agent 补充回答」。

### 查询

```go
snap, err := loop.Snapshot("run_abc123")
ids, err := loop.ListRuns()
```

HTTP：`GET /v1/runs/:id`。

---

## 长期记忆

跨 run 复用的事实库（默认关闭）。

```yaml
memory:
  longTerm:
    enabled: true
    dir: .agent-loop/memory
    maxEntries: 500
```

```go
// 写入
entry, err := loop.Remember(memory.LongTermEntry{
	Text: "客户 ACME 的退款限额是 $500，超过需财务总监审批",
	Tags: []string{"acme", "refund", "policy"},
})

// 检索（关键词 + tag 打分）
hits, err := loop.Recall("ACME 退款限额", 5)
```

检索算法（`FileLongTerm.Search`）：
查询分词（长度 > 2）→ 在 `Text` 与 `Tags` 中计数 →
tag 精确命中权重 2，文本包含权重 1 → 按分数降序、`Seq` 降序取前 N。

### 注入到 prompt

长期记忆不会自动进入上下文（自动注入会污染所有请求且不可控）：

```go
facts, _ := loop.Recall(userQuery, 5)
var block string
if len(facts) > 0 {
	var b strings.Builder
	b.WriteString("已知背景信息（来自历史记录，可能过时，与当前问题冲突时以当前问题为准）：\n")
	for _, f := range facts {
		fmt.Fprintf(&b, "- %s\n", f.Text)
	}
	block = b.String()
}

result, _ := loop.Run(ctx, "support", runner.Input{
	Message:                userQuery,
	AdditionalInstructions: block,   // 追加到 system prompt 末尾
}, runtime.RunOptions{})
```

### 让模型自己写记忆

```go
type rememberArgs struct {
	Fact string   `json:"fact" desc:"一句完整的事实陈述" minlen:"5"`
	Tags []string `json:"tags,omitempty" desc:"分类标签"`
}

func RememberTool(store memory.LongTermStore) *tool.Registered {
	return tool.Define(tool.Definition[rememberArgs]{
		Name:        "remember_fact",
		Description: "记录一条需要长期记住的事实。只在用户明确要求记住时使用。",
		Execute: func(ctx *tool.Context, a rememberArgs) (tool.Result, error) {
			entry, err := store.Add(memory.LongTermEntry{Text: a.Fact, Tags: a.Tags})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Content: "已记住：" + entry.Text}, nil
		},
	})
}
```

在 prompt 里约束触发条件，否则模型会记一堆无关内容。

---

## 自定义存储

实现接口接数据库：

```go
type PostgresStore struct{ pool *pgxpool.Pool }

func (s *PostgresStore) Load(runID string) (*memory.Snapshot, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, "select snapshot from runs where id=$1", runID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap memory.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func (s *PostgresStore) Save(snap *memory.Snapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`insert into runs (id, agent_id, status, updated_at, snapshot)
		 values ($1,$2,$3,now(),$4)
		 on conflict (id) do update set snapshot=$4, status=$3, updated_at=now()`,
		snap.RunID, snap.AgentID, snap.Status, raw)
	return err
}

// List / Delete 同理

loop, _ := runtime.Build(runtime.BuildOptions{Config: cfg, Store: &PostgresStore{pool}})
```

`FileStore` 会校验 runId 格式（只允许 `[A-Za-z0-9_.-]`）防路径穿越；
自定义实现也应做同等校验。

语义向量检索的长期记忆：

```go
func (s *PgVectorStore) Search(query string, limit int) ([]memory.LongTermEntry, error) {
	vec, err := s.embedder(query)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`select id, text, tags, created_at, seq from memories order by embedding <=> $1 limit $2`,
		pgvector.NewVector(vec), limit)
	// ...
}
```

替换内置词法检索，召回质量显著提升。

---

## 容量规划

| 场景 | 建议 |
|---|---|
| 单轮问答（无历史） | `sliding-window`, `keepLastTurns: 1` |
| 客服多轮（10 轮内） | `token-budget`, `keepLastTurns: 6`, `compactAfterTokens: 24000` |
| 长任务（几十轮工具） | `summary`, `keepLastTurns: 4`, `compactAfterTokens: 16000` |
| 批处理（每项独立） | 每个 item 一个 run，不复用 Conversation |

粗略估算：

```
每轮 token ≈ (历史消息数 × 平均消息长度) / 4（中文按 1 倍）+ 工具 schema 占用
工具 schema 占用 ≈ 工具数 × 120 token
```

8 个工具 ≈ 1000 token 固定开销。这也是「单 agent 暴露 ≤ 8 个工具」的另一条理由。
