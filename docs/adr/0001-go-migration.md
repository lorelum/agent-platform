# ADR 0001: Agent-Platform 迁移 Go——混合架构（Go 编排面 + TS 会话面）

- **Date:** 2026-09-05
- **Status:** Accepted
- **Related:** AP-99 v2.0（技术栈与架构决策，真源）

## Context

AgentPlatform 是自托管 Agent 运行平台：在 k3s 集群中以容器运行 codex / pi 等 coding agent，由控制面统一调度。当前仓库是 Bun + TypeScript monorepo（`apps/control-plane` 八模块 + `apps/web` + `packages/api` + `packages/skillhub`）。

**现状关键事实**：interaction 层（codex/opencode/pi 适配器）**全空占位**；control-plane 纯骨架；`apps/web` 是占位；`packages/skillhub` 占位。唯一有实质内容的是 `packages/api/openapi.yaml`（语言无关契约）与 `deploy/`（已验证 k3s 基线）。

**为什么现在迁移**：这是唯一不痛的机会窗口——交互层与控制面都未实现，迁移近乎零成本；一旦 codex 协议接入、会话流式、生命周期调度这些核心逻辑在 TS 里落地，迁移就是重写。

**技术选型分析（为何不是全 Go 或全 TS）**：

- **TS 生态优势在 agent 会话面**：codex/opencode 官方 SDK、MCP 官方 SDK 全 TS-first；Go 生态无成熟对应物。会话面要长期跟 agent 生态演进（协议版本、新能力），用官方 SDK 则官方跟进，自研要持续维护。
- **Go 生态优势在编排面**：k8s client-go 官方、并发模型、静态二进制、母语栈（开发者 Go 扎实、TS 一般）。基础设施（生命周期/调度/存储/API）用 Go 是正确选择。
- **agent-platform 定位 = agent 生态密集**：跑各种 agent + V2/V3 skill/tool 注入——会话面占长期重心，值得为生态用 TS。
- 全 Go（备选）：低估了会话面随生态演进的维护成本；全 TS 则编排面（基础设施）失去 Go 优势。→ 混合是两者平衡。

**约束与力**：

1. **核心定位**（AP-99 D0）：第一阶段（基础设施）是核心；V2/V3（skillhub/toolset/context/bridge）基于核心扩展。
2. **开发者语言**：Go 工程师主导（画像：Go 扎实、TS 一般）。TS 只碰薄会话面/前端可接受。
3. **契约面**：`openapi.yaml` 是 HTTP 契约唯一事实源（语言无关），保留提根。
4. **部署红线**：`deploy/baseline/` 是已验证基线，迁移不影响它；控制面接管 worker 供给后它才退役。
5. **密钥边界**（AP-11 / 出库 #22）：密钥仅存集群 Secret，仓库零明文密文。

## Decision

**Agent-Platform 迁移到 Go，形态为混合架构：Go 编排面（主进程）+ TS 会话面（常驻子进程，同进程混合）。**

### 架构

```
Go control-plane（编排面）：agent 生老病死/调度/状态/API/存储
   │  NDJSON stdio JSON-RPC（IPC，ipc/ 契约同源）
   ▼
TS runtime 子进程（会话面）：codex/opencode 会话（官方 SDK）+ MCP
   （每 worker 一个；node LTS 常驻）
前端：React（TS，独立构建，只连 Go）
```

### 分界 = 任务型 vs 会话型

- **任务型**（提交跑完拿结果）：pi → Go 编排面（taskqueue 触发）
- **会话型**（长连接流）：codex / opencode → TS 会话面（官方 SDK）

### 技术栈

| 关注 | Go 编排面 | TS 会话面 |
|---|---|---|
| 形态 | 单 module，internal/ | agent-runtime/（node LTS 常驻） |
| HTTP/WS | net/http + coder/websocket | — |
| SDK | client-go（k8s）、mark3labs/mcp-go **不用** | @openai/codex-sdk、@modelcontextprotocol/sdk（官方） |
| 存储 | SQLite（modernc 纯 Go）+ goose | — |
| 任务队列 | 接口化 taskqueue（V1 SQLite + P3 评估 river） | — |
| 前端 | — | React（web/，独立构建） |
| IPC | NDJSON stdio JSON-RPC（ipc/ 契约同源） | 同左 |

### 关键决策（AP-99 v2.0 D0-D16 为准）

- **codexclient Go 自研废弃**：会话面走 TS 官方 SDK（P0.5 spike 降级为技术验证）
- **MCP 全放 TS**（官方 SDK）；**web 改 TS React**
- **TS runtime 每 worker 一个**（node LTS 常驻单子进程）；Go 经 stdio 管理（spawn/健康/重启）
- **IPC = NDJSON**；崩溃恢复标 failed + resume 提示（自动 resume 后置）
- **TS 会话层零密钥**：codex base_url 走 llm-gateway，key 只在 gateway
- **前端只连 Go**，Go 统一转发会话流
- **新模块**：internal/runtime（TS 子进程管理）+ agent-runtime/（TS）+ ipc/（契约）+ web/（React）

### 目录树定稿

见 AP-99 v2.0 §4（Go internal/ + agent-runtime/ TS + ipc/ + web/ + openapi/ + deploy/ + docs/adr/）。

## Consequences

**Positive:**

- 会话面用官方 SDK：codex/MCP 协议演进由官方跟进，省自研维护
- 生态对接（V2 skill/V3 tool 注入）在 TS 生态内顺滑
- 编排面（基础设施）在 Go 母语栈 + client-go + 静态二进制
- 前端 React 与 TS 会话面同栈

**Negative / accepted risk:**

- **镜像带 node**（TS runtime 子进程）：非零运行时（单二进制卖点让位于生态）
- **两栈维护**：Go + TS（TS 只碰会话面/前端）
- **IPC 边界要设计好**：NDJSON 协议是混合架构命脉（ipc/ 契约同源）
- TS runtime 崩溃恢复是故障模式（保守：标 failed + resume 提示）
- 已落代码（P0/P1）：config/storage/http 等编排面部分仍有效继续用；codexclient 未落代码无浪费

**Follow-ups:**

- AP-99 v2.0 为真源；分阶段 P1.5（TS runtime/IPC）→ P2（TS 会话面）→ P3（taskqueue/k8s/pi）→ P4-P6
- 部署形态改双运行时容器

## References

- AP-99 v2.0（真源，D0-D16 全文 + 目录树 + IPC 契约草案 + 分阶段）
- 相关 issue：#34（对齐）/ #35（spike）/ #36 / #37
