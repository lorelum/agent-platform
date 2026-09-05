# ADR 0001: Agent-Platform 从 Bun+TypeScript 迁移 Go

- **Date:** 2026-09-04
- **Status:** Superseded by 0002（2026-09-05：全 Go → 混合架构）
- **Related:** AP-99（技术栈 Go 化与长远架构决策，定稿）

## Context

AgentPlatform 是自托管 Agent 运行平台：在 k3s 集群中以容器运行 codex / pi 等 coding agent，由控制面统一调度。当前仓库是 Bun + TypeScript monorepo（`apps/control-plane` 八模块 + `apps/web` + `packages/api` + `packages/skillhub`）。

**现状关键事实**：interaction 层（codex/opencode/pi 适配器）**全空占位**；control-plane 纯骨架；`apps/web` 是占位；`packages/skillhub` 占位。唯一有实质内容的是 `packages/api/openapi.yaml`（语言无关契约）与 `deploy/`（已验证 k3s 基线）。

**为什么现在迁移**：这是唯一不痛的机会窗口——交互层与控制面都未实现，迁移近乎零成本；一旦 codex 协议接入、会话流式、生命周期调度这些核心逻辑在 TS 里落地，迁移就是重写。

**约束与力**：

1. **核心定位**（AP-99 D0）：第一阶段（基础设施：k8s 编排 + 生命周期 + 调度 + 交互接入）是核心；V2/V3（skillhub 动态检索、toolset/context/bridge 插槽）是基于核心的扩展。架构以核心为第一优先。
2. **开发者语言**：项目由 Go 工程师主导（画像：Go 后端扎实；Bun/TS 仅"能写但不深"）。solo 主导项目，语言选型第一权重是"能否写到最好"，不是生态 SDK 数量。
3. **契约面**：`packages/api/openapi.yaml` 是 HTTP 契约唯一事实源（语言无关），必须保留。
4. **部署红线**：`deploy/baseline/` 是已验证基线（密钥集群 Secret、版本 pin、五脚本），迁移不影响它；控制面接管 worker 供给后它才退役。
5. **密钥边界**（AP-11 / 出库 #22）：密钥仅存集群 Secret，仓库零明文密文。迁移不得破坏。

**备选方案**：

- A. 保持 Bun+TS：基础设施核心用非母语栈写，服务端基础设施上 TS 无优势；不选。
- B. 全 Go 单二进制（选定）：内核 Go + 前端 templ/htmx 内嵌 + SQLite + k8s client-go。
- C. 核心 Go + 入口 TS：半 Go 半 TS 最差中间态——引 node 运行时 + 跨栈契约维护；不选（web 是占位，清掉成本最低）。
- D. 迁移到其它语言（Rust 等）：非母语、迭代慢；不选。

## Decision

**Agent-Platform 迁移到 Go，形态为全 Go 单二进制。**

### 技术栈

| 关注 | 选择 |
|---|---|
| Module | 单 module `github.com/lorelum/agent-platform`，全 `internal/` |
| HTTP | net/http（stdlib 1.22+ ServeMux）或 chi |
| WS/SSE | coder/websocket + net/http SSE |
| 前端 | templ + htmx + go:embed（`apps/web` TS 占位 P0 清掉） |
| 契约 | openapi.yaml 提根 `openapi/` 唯一源；Go 生成物不提交（CI gen+diff） |
| SQLite | modernc.org/sqlite（纯 Go，无 cgo）——**只管控制面元数据**（agent/session/skill 读多写少） |
| 任务队列 | taskqueue **接口化**（按调度能力定义：delay/priority/retry/dead-letter）；V1 SQLite 实现，P3 评估 river |
| k8s | client-go（lifecycle/k8s 唯一下沉点） |
| MCP | mark3labs/mcp-go（V1 就落：经 MCP 暴露 agent 会话） |
| 迁移 | pressly/goose；日志 log/slog；配置 env/flags |
| 认证 | API token + 部署面 mTLS 双层；内嵌前端登录 P1 做 |

### 架构锚点

- **Session = 控制面工作单元**：聚合 lifecycle/interaction/taskqueue/stream（一个"任务"= 起容器→跑 agent→收结果），**非** codex thread 薄封装。不持上游密钥、不持 k8s source of truth（Pod 是）。
- **协议层 vs 适配层单向依赖**：`codexclient`（纯协议，零业务）→ `interaction`（策略适配）。opencode/pi 同构。
- **index/ 检索内核共享**：skillhub 与 V3 toolset 动态检索消费同一底层，不重复造。
- **最小事件模型**：P0 定义 session/lifecycle 关键事件（channel pub/sub），bridge 只是订阅者。
- **V3 插槽只留 contracts 接口**：toolset/context/bridge 接口先放 `contracts/`，实现模块 V2/V3 真开工再加（不预挖空目录）。

### 目录树定稿

```
cmd/control-plane + internal/{config,http,api,k8s,lifecycle,taskqueue,storage,session,codexclient,interaction,mcp,index,skillhub,contracts} + openapi/ + deploy/ + docs/adr/
```

（web 前端经 templ/htmx go:embed 内嵌进二进制，无独立 web 目录——TS 占位 P0 清掉）

### 迁移节奏

- P0：ADR（本文件）+ 契约提根 + TS 占位清理（web）
- P0.5：**codexclient spike**（最高风险前置验证）：Go 最小客户端连 codex app-server 走通 thread/start→turn/start→stream + tools/list；判据 = 自研 ≤300 行且状态机可控 → 全 Go，否则交互层独立封装
- P1：Go 骨架（config/http/storage(SQLite)/k8s client/lifecycle）+ 前端认证闭环
- P2：codexclient + interaction 适配器 + session 流式
- P3：taskqueue（接口化 + SQLite 实现 + river 评估）+ 调度闭环
- P4：skillhub 落地（V2：注册 + 最小检索注入，消费 index/）
- P5：V3 插槽 contracts + 最小 bridge（如飞书 echo）
- P6：删 TS 控制面树，README/AGENTS 更新

## Consequences

**Positive:**

- 基础设施核心（k8s 编排/生命周期/调度/并发会话）落在 Go 母语栈 + client-go 官方 + 并发模型
- 单二进制交付（go:embed 前端）：零 node 运行时、部署一个文件；滚动/回滚复用现有 deploy 流程
- 无 cgo → 静态二进制、交叉编译干净（三平台 + 容器）
- 契约仍是 OpenAPI 唯一源，TS 前端将来按需加回不锁死
- 引擎 transport-agnostic：未来 bridge/服务端是插槽，不动内核
- deploy/baseline 基线不受影响（控制面接管 worker 供给前保持）

**Negative / accepted risk:**

- **codexclient 曾是最在技术风险，已消（P0.5 spike 2026-09-05）**：Go 自研 177 行走通 initialize/thread/start/turn/start/事件流（含真实模型推理流），判据 ≤300 行达标 → 交互层全 Go 维持。协议要点（v2 schema/驼峰/input 联合体）已记录供 P2 实现
- MCP Go 库（mark3labs/mcp-go）比官方 TS SDK 年轻。缓解：V1 MCP 面窄（暴露 agent 会话），协议边界隔离
- 前端 Go（templ/htmx）上限是"够用"：管理页够，复杂前端交互（拖拽编排/富文本）做不了。缓解：API 是 OpenAPI，真需要时 TS 随时加回
- 单二进制非"轻量"（client-go 使其 50-100MB+）：价值在零运行时依赖 + 部署一个文件，非体积
- 迁移工作量：现有 TS 骨架（含 openapi 契约维护链）退役重写。缓解：interaction/web/skillhub 全占位，实质迁移成本集中在 P2 codexclient

**Follow-ups:**

- issue #34 对齐结论（本 ADR 随对齐更新）
- P0.5 spike 结论回填 AP-99 / 本 ADR
- V2/V3 实现时 contracts 接口逐槽落地（toolset/context/bridge）
- 控制面接管 worker 供给后 deploy/baseline 退役（独立 issue）

## References

- 设计真源：AP-99（技术栈 Go 化与长远架构决策）
- 对齐 issue：lorelum/agent-platform#34
- 相关红线：AGENTS.md（密钥集群 Secret）、deploy/baseline/（已验证基线）
