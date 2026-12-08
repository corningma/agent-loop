# 10 · 部署

Go 版最大的优势：**单静态二进制**。

---

## 构建

```bash
go build ./...
go test -race ./...
go build -trimpath -ldflags="-s -w" -o agent-loop ./cmd/agent-loop
```

产物：

```
agent-loop        约 10MB（含 net/http、yaml）
```

交叉编译：

```bash
GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/agent-loop-linux-amd64 ./cmd/agent-loop
GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/agent-loop-linux-arm64 ./cmd/agent-loop
GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/agent-loop-darwin-arm64 ./cmd/agent-loop
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/agent-loop.exe ./cmd/agent-loop
```

完全静态（无 glibc 依赖）：

```bash
CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o agent-loop ./cmd/agent-loop
```

嵌入版本信息：

```bash
go build -ldflags "-s -w -X main.version=$(git describe --tags --always)" -o agent-loop ./cmd/agent-loop
```

---

## 目录约定

```
/app/
  agent-loop                   # 二进制
  config/
    base.yaml
    prod.yaml
    prompts/*.md
  .agent-loop/                 # 运行时数据（挂载卷）
    runs/                      # 快照
    traces/                    # JSONL 追踪
    memory/                    # 长期记忆
```

配置里的相对路径基于**配置文件所在目录**，所以：

```bash
cd /app && ./agent-loop serve --config config/prod.yaml
```

`config/prod.yaml` 里的 `dir: ../.agent-loop/runs` 或绝对路径均可。

---

## Dockerfile

```dockerfile
# ---------- build ----------
FROM golang:1.22-alpine AS build
WORKDIR /src

# Cache dependencies separately from source.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
      -trimpath -ldflags="-s -w" \
      -o /out/agent-loop ./cmd/agent-loop

# ---------- runtime ----------
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=build /out/agent-loop /app/agent-loop
COPY --chown=nonroot:nonroot config /app/config

USER nonroot:nonroot
EXPOSE 8787

ENTRYPOINT ["/app/agent-loop"]
CMD ["serve", "--config", "config/prod.yaml"]
```

镜像约 **15MB**（distroless static + 二进制）。
没有 shell、没有 node、没有 libc——攻击面极小。

需要 CA 证书访问外部 API 时用 `distroless/static-debian12:nonroot`（已含 CA），
或用 `alpine` + `ca-certificates`。

---

## docker compose

```yaml
services:
  agent-loop:
    build: .
    command: ["serve", "--config", "config/prod.yaml"]
    ports: ["127.0.0.1:8787:8787"]
    environment:
      OPENAI_API_KEY: ${OPENAI_API_KEY}
      AGENT_LOOP_API_KEY: ${AGENT_LOOP_API_KEY}
      AGENT_LOOP_LOG_LEVEL: info
    volumes:
      - agent-data:/app/.agent-loop
    read_only: true
    tmpfs:
      - /tmp
    security_opt:
      - no-new-privileges:true
    deploy:
      resources:
        limits: { cpus: '2', memory: 512M }
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "/app/agent-loop", "version"]   # distroless 无 curl
      interval: 30s
      timeout: 3s
      retries: 3

volumes:
  agent-data:
```

> distroless 没有 `curl`/`wget`。健康检查用 k8s 的 `httpGet`，或在本机镜像里放一个
> 内置的 `--healthcheck` 子命令（十几行 `net/http` GET）。

---

## 环境变量

| 变量 | 必填 | 说明 |
|---|---|---|
| `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` / … | 按需 | 由 `apiKeyEnv` 决定名字 |
| `AGENT_LOOP_API_KEY` | 生产建议 | HTTP Bearer token |
| `AGENT_LOOP_LOG_LEVEL` | 否 | `debug`/`info`/`warn`/`error`/`silent` |
| `AGENT_LOOP_SERVER_PORT` | 否 | 覆盖端口 |
| `AGENT_LOOP_SERVER_HOST` | 否 | 覆盖监听地址 |
| `AGENT_LOOP_MODEL` | 否 | 覆盖默认模型 |
| `AGENT_LOOP_MAX_TURNS` | 否 | 覆盖默认轮次上限 |
| `AGENT_LOOP_MAX_COST_USD` | 否 | 覆盖默认成本上限 |

**永远不要把密钥写进配置文件或镜像层。** 用 Secret Manager / k8s Secret / 环境变量。

---

## Kubernetes

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agent-loop
spec:
  replicas: 3
  template:
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        seccompProfile: { type: RuntimeDefault }
      containers:
        - name: agent-loop
          image: registry/acme/agent-loop:1.0.0
          args: ["serve", "--config", "config/prod.yaml"]
          ports: [{ containerPort: 8787 }]
          envFrom:
            - secretRef: { name: agent-loop-secrets }
          env:
            - { name: AGENT_LOOP_LOG_LEVEL, value: info }
          resources:
            requests: { cpu: 100m, memory: 128Mi }
            limits:   { cpu: "2",  memory: 512Mi }
          readinessProbe:
            httpGet: { path: /health, port: 8787 }
            initialDelaySeconds: 2
            periodSeconds: 10
          livenessProbe:
            httpGet: { path: /health, port: 8787 }
            periodSeconds: 30
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: { drop: ["ALL"] }
          volumeMounts:
            - { name: data, mountPath: /app/.agent-loop }
      volumes:
        - name: data
          persistentVolumeClaim: { claimName: agent-loop-data }
```

### 多实例

- **服务无状态**：每个请求独立完成，可自由扩缩容。
- **例外**：`GET /v1/runs/:id/events` 只对产生该 run 的进程有效。
  多实例用共享存储或直接用 `GET /v1/runs/:id` + 追踪文件。
- **快照卷**：`ReadWriteMany`（NFS/EFS）可跨实例 `Resume`；
  `ReadWriteOnce` 时每个 Pod 独立（`Resume` 只能落到同一 Pod，需要 session affinity）。
- **长期记忆**：`FileLongTerm` 是单实例语义。多实例请换成数据库实现。

---

## 容量

| 指标 | 单实例参考 |
|---|---|
| 并发 run | 50–200（Go 的 goroutine 很便宜，瓶颈永远在 provider 限流） |
| 单 run 内存 | 约 50–200 KB（消息历史占主要部分）|
| 单 run 延迟 | 1–3 轮 2–8s；10 轮工具调用 20–60s |
| 常驻内存 | 20–40 MB |
| 启动时间 | <10ms |

真正的瓶颈是 **provider 的 RPM/TPM**。规划时按配额反推并发。

### 并发控制

```go
sem := make(chan struct{}, 50)   // 全局最多 50 个并发 run

http.HandleFunc("/runs", func(w http.ResponseWriter, r *http.Request) {
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		http.Error(w, "too many concurrent runs", http.StatusTooManyRequests)
		return
	}
	// ... loop.Run
})
```

### 超时

- HTTP 层：请求断开自动 cancel run（已内置）。
- 网关：`proxy_read_timeout` ≥ 300s（SSE 需要长连接）。
- 业务层：`budget.maxWallClock` 兜底。

---

## 灰度与回滚

配置驱动的最大好处：**改行为不用改代码**。

```bash
# 1. 新配置文件
cp config/prod.yaml config/prod-v2.yaml
# 编辑：换模型 / 调 prompt / 改预算

# 2. canary 实例指向它
kubectl set env deploy/agent-loop-canary AGENT_LOOP_CONFIG_REF=v2
# 3. 观察 canary 的 run.error 率和 costUsd
# 4. 全量或回滚（改回即可）
```

### Prompt 版本管理

`systemPromptFile` 让 prompt 成为普通文本文件：

- 放 git，用 PR review 变更；
- 文件名带版本：`prompts/triage-v3.md`，配置里切换；
- CI 里跑 eval 套件对比新旧 prompt（见 [12-evaluation.md](12-evaluation.md)）。

---

## 数据保留

`.agent-loop/` 会持续增长。

```bash
# 保留 7 天的追踪
find .agent-loop/traces -name '*.jsonl' -mtime +7 -delete

# 保留 30 天的快照
find .agent-loop/runs -name '*.json' -mtime +30 -delete
```

```yaml
apiVersion: batch/v1
kind: CronJob
metadata: { name: agent-loop-cleanup }
spec:
  schedule: "0 3 * * *"
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: cleanup
              image: busybox
              command: ["sh", "-c", "find /data/traces -name '*.jsonl' -mtime +7 -delete"]
              volumeMounts: [{ name: data, mountPath: /data }]
```

生产更推荐把追踪发到 Loki/ELK，快照存数据库，本地文件只作缓冲。

---

## 上线检查清单

- [ ] `go build ./...` 通过
- [ ] `go test -race ./...` 全绿
- [ ] `agent-loop validate --config config/prod.yaml` 通过
- [ ] 所有密钥来自环境变量 / Secret，配置文件中无明文
- [ ] `server.host` 不是 `0.0.0.0`（或在网关之后）
- [ ] `server.apiKey` 已设置
- [ ] `observability.jsonLogs: true`，日志能被采集
- [ ] `observability.trace: true`，追踪目录可写且有清理策略
- [ ] 每个 agent 都配了 `budget.maxCostUsd` 和 `maxTurns`
- [ ] 每个 agent 都配了 `policy.allow`（最小权限）
- [ ] `http_request` 配了 `AllowHosts`（如果启用）
- [ ] 破坏性工具在 `policy.requireApproval` 里
- [ ] 输入防护（`pii` / `max-length`）已启用
- [ ] 至少一套 eval 能在 CI 里跑
- [ ] `/health` 探针已配
- [ ] 资源 limits 已配（CPU/内存）
- [ ] 数据保留/清理策略已定
- [ ] 演练过：provider 完全不可用时业务表现如何（降级提示？）

---

## CI 示例

```yaml
name: ci
on: [push, pull_request]

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version: '1.22'
          cache: true

      - run: go build ./...
      - run: go vet ./...
      - run: go test -race -count=1 ./...

      # 例配置的 Go action 属于 trip-flow 自己的 module，必须进目录跑
      - name: Run the example flow offline
        run: cd examples/trip-flow && go run . -mock -dry-run -choices "train,confirm,hotel-a"

      - name: Deterministic eval gate
        run: go run ./cmd/agent-loop eval --suite smoke --min-score 1.0
```
