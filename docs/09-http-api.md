# 09 · HTTP API

零依赖 HTTP 服务（`net/http`），支持同步、SSE 流式与流程执行。

```go
srv := server.New(loop, cfg.Server, loop.Logger())
http.ListenAndServe(cfg.Server.Addr(), srv.Handler())
```

或 CLI：

```bash
go run ./cmd/agent-loop serve --config agent-loop.yaml --port 8787
```

---

## 端点总表

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/health` | 存活探针（不需要鉴权） |
| GET | `/v1/agents` | 列出 agent |
| GET | `/v1/flows` | 列出流程及节点 |
| GET | `/v1/tools` | 列出注册的工具 |
| POST | `/v1/runs` | 执行 run（支持 SSE） |
| GET | `/v1/runs/:id` | 读取持久化快照 |
| POST | `/v1/runs/:id/resume` | 基于快照续跑 |
| GET | `/v1/runs/:id/events` | SSE：回放 + 订阅某次 run |
| POST | `/v1/flows/:name/run` | 执行流程 |

---

## 鉴权

配置了 `server.apiKey` 时，`/v1/**` 全部要求：

```
Authorization: Bearer <apiKey>
```

`/health` 始终开放（供探活）。

```yaml
server:
  apiKey: ${AGENT_LOOP_API_KEY}
```

失败返回 `401 {"error":{"code":"UNAUTHORIZED","message":"invalid or missing bearer token"}}`。

---

## POST /v1/runs

### 请求

```json
{
  "agent": "support",
  "message": "订单 A1001 到货破损",
  "inputs": { "orderId": "A1001", "customerId": "C7" },
  "meta": { "tenant": "acme", "ticketId": "T-1" },
  "stream": false
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `agent` | string | ✅ | agent id |
| `message` | string | ✅ | 用户输入 |
| `inputs` | object | — | 结构化输入，工具通过 `ctx.Inputs` 读 |
| `meta` | object | — | 透传到结果与快照 |
| `stream` | bool | — | 等价于 `Accept: text/event-stream` |

### 同步响应 `200`

```json
{
  "runId": "run_61c4ce8f8a24",
  "agentId": "support",
  "status": "completed",
  "output": "您的订单已安排重新发货，预计 3 日内送达。",
  "structured": { "category": "refund", "urgency": "p2" },
  "turns": 3,
  "usage": { "inputTokens": 4210, "outputTokens": 320, "totalTokens": 4530 },
  "costUsd": 0.00194,
  "durationMs": 2841,
  "toolCalls": [
    {
      "turn": 1, "callId": "c1", "name": "lookup_order",
      "args": { "orderId": "A1001" },
      "result": "订单 A1001：状态=delivered...",
      "isError": false, "durationMs": 142
    }
  ],
  "messages": [ ... ],
  "meta": { "tenant": "acme" }
}
```

`status` 为 `failed` 时返回 **500**，body 仍是同一个 `Result` 结构（含 `error`）。

### 流式响应（SSE）

```
Content-Type: text/event-stream; charset=utf-8
Cache-Control: no-cache, no-transform
X-Accel-Buffering: no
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
data: {"runId":"...","status":"completed","output":"...",...}
```

- 事件名 = 事件类型。
- 结束帧固定 `event: result`；异常时 `event: error`。
- 客户端断开 → 请求 context 取消 → run 变成 `cancelled`。

---

## GET /v1/runs/:id

读取持久化快照（需 `memory.persist: true`）。

```json
{
  "version": 1,
  "runId": "run_abc",
  "agentId": "support",
  "status": "completed",
  "createdAt": "...",
  "updatedAt": "...",
  "messages": [...],
  "turns": 3,
  "usage": {...},
  "costUsd": 0.00194,
  "state": { "outcome": "..." },
  "result": {...},
  "meta": { "tenant": "acme" }
}
```

不存在返回 `404`。

---

## POST /v1/runs/:id/resume

```json
{ "message": "客户同意了这个方案，继续处理", "inputs": {} }
```

基于快照历史重新执行（同一个 runId）。响应同 `POST /v1/runs`。
`message` 省略时用快照里最后一条 user 消息。

---

## GET /v1/runs/:id/events

SSE 订阅。先回放已产生的全部事件，然后实时推送。run 结束时回放完即关闭。

只对**本进程内存中的 run** 有效（最近 200 个）。
长期审计用 `GET /v1/runs/:id` 或追踪文件。

---

## POST /v1/flows/:name/run

```json
{
  "input": { "message": "订单 A1001 破损", "orderId": "A1001" }
}
```

### 响应 `200`

```json
{
  "runId": "flowrun_xxx",
  "flow": "support-triage",
  "status": "completed",
  "outputs": {
    "normalise": { "message": "...", "orderId": "A1001" },
    "classify": { "result": { "category": "refund", "urgency": "p2" } },
    "route": "gather",
    "gather": { "orderLookup": {...}, "policyLookup": {...} },
    "draft": { "reply": "..." },
    "review": { "approved": true },
    "record": "stored \"outcome\"",
    "done": { "status": "sent" }
  },
  "trace": [
    { "nodeId": "normalise", "kind": "transform", "status": "ok", "durationMs": 0, "visits": 1 },
    { "nodeId": "classify", "kind": "agent", "status": "ok", "durationMs": 1203, "visits": 1 }
  ],
  "result": { "status": "sent" },
  "durationMs": 8420
}
```

失败返回 `500`，含 `error: { code, message }`。

### 审批

HTTP 层**不内置审批交互通道**。含审批节点的流程需要通过代码提供审批人。
生产实践两条路：

**A. 审批走外部系统**（推荐）

```go
// worker 进程消费队列
result, _ := loop.RunFlow(ctx, flowName, input, runtime.FlowOptions{
	Approver: func(ctx context.Context, question string) (bool, error) {
		approvalID, _ := slack.PostApprovalCard(question)
		return waitForReaction(ctx, approvalID, time.Hour)
	},
})
```

**B. 把流程拆成两段**
第一段跑到「待审批」结束并存库；审批通过后调第二段。HTTP 层不需要长连接。

---

## 错误响应

```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "`agent` and `message` are required",
    "details": { }
  }
}
```

### 错误码 → HTTP 状态

| code | HTTP | 含义 |
|---|---|---|
| `VALIDATION_FAILED` | 400 | 请求体不合法 |
| `CONFIG_INVALID` | 400 | 配置问题（agent/model 不存在等） |
| `UNAUTHORIZED` | 401 | 缺少/错误 token |
| `NOT_FOUND` | 404 | 未知路由 / 不存在的 run |
| `TOOL_NOT_FOUND` | 404 | 未知工具 |
| `GUARDRAIL_BLOCKED` | 422 | 被防护拦截 |
| `BUDGET_EXCEEDED` | 429 | 超出预算 |
| `ABORTED` | 499 | 客户端取消 |
| `PROVIDER_ERROR` | 500 | 模型调用失败 |
| `INTERNAL` | 500 | 未预期错误 |

---

## 安全建议

```yaml
server:
  host: 127.0.0.1         # 生产放在网关后面，不要直接 0.0.0.0
  apiKey: ${AGENT_LOOP_API_KEY}
  cors: false             # 除非有跨域前端
  maxBodyBytes: 1000000   # 1MB 上限
```

- 反向代理负责 TLS、限流、IP 白名单。
- `apiKey` 只是最简门禁。生产建议网关层接 OIDC/JWT，把用户身份放进 `meta`。
- 服务本身无状态（除内存中的 run registry），可水平扩展；
  但 `GET /v1/runs/:id/events` 只对产生该 run 的实例有效——多实例需要共享事件存储。

---

## 客户端示例

### Go

```go
type runRequest struct {
	Agent   string         `json:"agent"`
	Message string         `json:"message"`
	Inputs  map[string]any `json:"inputs,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
}

func askSupport(ctx context.Context, message string, meta map[string]any) (*agentrun.Result, error) {
	body, _ := json.Marshal(runRequest{Agent: "support", Message: message, Meta: meta})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/runs", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer "+apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var payload struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&payload)
		return nil, fmt.Errorf("%s: %s", payload.Error.Code, payload.Error.Message)
	}

	var result agentrun.Result
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}
```

### Python

```python
import requests

def run_agent(message: str, inputs: dict | None = None) -> dict:
    res = requests.post(
        f"{BASE}/v1/runs",
        headers={"Authorization": f"Bearer {KEY}"},
        json={"agent": "support", "message": message, "inputs": inputs or {}},
        timeout=120,
    )
    body = res.json()
    if res.status_code >= 400 and "error" in body:
        raise RuntimeError(f"{body['error']['code']}: {body['error']['message']}")
    return body
```

### cURL

```bash
# 同步
curl -s -X POST localhost:8787/v1/runs \
  -H 'content-type: application/json' \
  -d '{"agent":"support","message":"hi"}' | jq

# 流式
curl -N -X POST localhost:8787/v1/runs \
  -H 'content-type: application/json' \
  -H 'accept: text/event-stream' \
  -d '{"agent":"support","message":"hi"}'

# 流程
curl -s -X POST localhost:8787/v1/flows/support-triage/run \
  -H 'content-type: application/json' \
  -d '{"input":{"message":"破损","orderId":"A1001"}}' | jq '.trace'
```
