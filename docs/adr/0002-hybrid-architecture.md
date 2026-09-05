# ADR 0002: 从全 Go 迁移到混合架构（Go 编排面 + TS 会话面）

- **Date:** 2026-09-05
- **Status:** Accepted
- **Supersedes:** ADR 0001（全 Go 单二进制）
- **Related:** AP-99 v2.0（技术栈决策，2026-09-05 定稿）

## Context

ADR 0001 决定全 Go 单二进制（含 codex 协议 Go 自研，经 P0.5 spike 验证 177 行可行）。但进一步分析后，该决策低估了 agent 生态对接的长期成本：

1. **agent 生态是 TS-first**：codex / opencode 官方 SDK、MCP 官方 SDK 全部 TS。Go 生态无成熟对应物，自研 codex 协议虽可行（spike 证明），但**要持续跟进 codex 协议演进**——这是长期维护成本，不是一次性投入。
2. **agent-platform 的定位是 agent 生态密集**：跑各种 agent + 未来 skill/tool 注入（V2/V3），会话面要长期跟生态走。
3. **"协议封装隔离"低估了会话面的演进成本**：codex 协议会变（版本演进、新能力），自研封装要跟着改；用官方 SDK 则官方跟进。

**保留**：ADR 0001 的 Go 编排面判断仍成立——基础设施（k8s 编排/生命周期/调度/存储/API）用 Go 是正确选择，client-go 官方、并发模型、母语栈。

## Decision

**从全 Go 改为混合架构：Go 编排面 + TS 会话面（同进程混合）。**

### 架构

```
Go control-plane（编排面）：agent 生老病死/调度/状态/API/存储
   │  NDJSON stdio JSON-RPC（IPC，ipc/ 契约同源）
   ▼
TS runtime 子进程（会话面）：codex/opencode 会话（官方 SDK）+ MCP
   （每 worker 一个；node LTS 常驻）
前端：React（TS，独立构建，只连 Go）
```

### 关键决策（AP-99 v2.0 D0-D16 全文为准，此处摘要）

- **分界 = 任务型 vs 会话型**（D16）：pi（任务型）留 Go；codex/opencode（会话型）进 TS
- **codexclient Go 自研废弃**（D4）：会话面走 TS 官方 SDK；P0.5 spike 降级为技术验证
- **MCP 全放 TS**（D3）：@modelcontextprotocol/sdk 官方；不引 mark3labs/mcp-go
- **web 改 TS React**（D3b）：templ/htmx 前提（全 Go 无 node）消失
- **TS runtime 每 worker 一个**（D11），node LTS 常驻单子进程
- **IPC = NDJSON**（D12）；**崩溃恢复标 failed + resume 提示**（D13，自动 resume 后置）
- **TS 会话层零密钥**（D14）：codex base_url 走 llm-gateway，key 只在 gateway
- **前端只连 Go，Go 统一转发流**（D15）
- **新模块**：internal/runtime（TS 子进程管理）+ agent-runtime/（TS 源码）+ ipc/（契约）+ web/（React）

### 目录树定稿

见 AP-99 v2.0 §4（Go internal/ + agent-runtime/ TS + ipc/ + web/ + openapi/）。

## Consequences

**Positive:**

- 会话面用官方 SDK：codex/MCP 协议演进由官方跟进，省自研维护
- 生态对接（V2 skill/V3 tool 注入）在 TS 生态内顺滑
- Go 编排面判断保留：基础设施仍在母语栈 + client-go
- 前端 React 与 TS 会话面同栈，交互自然

**Negative / accepted risk:**

- **镜像带 node**（TS runtime 子进程）：非"零运行时"——v1.0 单二进制卖点让位于生态（AP-99 §6 接受）
- **两栈维护**：Go + TS（TS 只碰薄会话面/前端，可接受）
- **IPC 边界要设计好**：Go↔TS 的 NDJSON 协议是混合架构命脉，接口要稳定（ipc/ 契约同源）
- TS runtime 崩溃恢复是故障模式（D13 保守处理，自动 resume 后置）
- **已落代码**：P0/P0.5/P1 部分（go.mod/cmd/config/storage/http）基于全 Go 写——其中编排面部分（config/storage/http）仍有效，继续用；codexclient 相关未落代码，无浪费

**Follow-ups:**

- AP-99 v2.0 为真源；本 ADR 是其仓库内固化
- P1.5（TS runtime 骨架）+ P2（TS 会话面 codex SDK）按 v2.0 分阶段推进
- 部署形态改双运行时容器（§6）

## References

- AP-99 v2.0（真源，D0-D16 全文）
- Supersedes: ADR 0001
- 相关：issue #34/#35/#36/#37
