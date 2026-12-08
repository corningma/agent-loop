# 文档索引

| 文档 | 内容 | 适合谁 |
|---|---|---|
| [01-quickstart.md](01-quickstart.md) | 从零到第一个可用 agent，含真实 provider 配置 | 第一次接入 |
| [02-configuration.md](02-configuration.md) | 每个配置字段的含义、默认值、常见组合 | 业务接入 |
| [03-architecture.md](03-architecture.md) | 分层、调用链、扩展点、设计取舍 | 需要改框架 |
| [04-tools.md](04-tools.md) | 写工具、struct tag 约束、副作用声明、测试 | 接入内部系统 |
| [05-flows.md](05-flows.md) | 9 种节点全解 + 编排范式 | 编排多步业务 |
| [06-guardrails.md](06-guardrails.md) | 四阶段防护、自定义 detector、误报调优 | 安全/合规 |
| [07-memory.md](07-memory.md) | 分段压缩算法、快照恢复、长期记忆 | 长对话场景 |
| [08-observability.md](08-observability.md) | 事件模型、追踪文件、接监控、成本归因 | SRE/运维 |
| [09-http-api.md](09-http-api.md) | 全部端点、SSE 协议、错误码 | 后端对接 |
| [10-deployment.md](10-deployment.md) | 单二进制打包、容器、容量与限流 | 上线 |
| [11-extending.md](11-extending.md) | 自定义 Provider / Tool / Guardrail / Store / 节点 | 二次开发 |
| [12-evaluation.md](12-evaluation.md) | 评测编写、CI 门禁、回归基线 | 质量保障 |
| [13-troubleshooting.md](13-troubleshooting.md) | 常见错误码与排查路径 | 排障 |
| [14-migration.md](14-migration.md) | 从 TypeScript 版迁移，含完整 API 对照 | 迁移 |

## 阅读路径

**只想用起来**
`01-quickstart` → `02-configuration` → `09-http-api`

**要接内部系统**
`04-tools` → `05-flows` → `11-extending`

**要上线**
`08-observability` → `10-deployment` → `12-evaluation`

**要改框架**
`03-architecture` → `11-extending` → 源码

**从 TS 版迁过来**
`14-migration` → `02-configuration`（时长字段差异）
