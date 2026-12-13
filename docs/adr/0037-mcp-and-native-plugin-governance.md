# ADR 0037: MCP 显式注入与原生 Plugin/Hook 治理

- **状态**：Accepted（承接 [#351](https://github.com/lorelum/agent-platform/issues/351)、[#353](https://github.com/lorelum/agent-platform/issues/353)、[#380](https://github.com/lorelum/agent-platform/issues/380)）
- **关联范围**：`internal/controlplane/assembly/{mcp,plugins}`、`internal/workercontract/mcpprojection`、`workers/resident/{mcp-config,omp-plugin-inventory.mjs}`、`workers/ops-runtime/src/{mcp,plugins}`、`agents/omp/resident/adapt-mcp.mjs`

## 决策摘要

平台对 MCP 与原生 Plugin/Hook 采用显式装配与强边界治理：MCP 仅支持 stdio 与 Streamable HTTP，全部 `env`/`header` 仅存集群 Secret，原生敏感文件只在内存卷（`/run/platform-mcp`）按精确平台名字范围重建，绝不接管或覆盖用户手工同名项；Plugin 维护独立来源与条目库，仅显式安装、启停或按原生边界更新，Hook 始终作为 Plugin 附属能力与启用开关、源码哈希信任严格分离。

## 背景与关键约束

原生 Agent 将 MCP 凭据与普通配置混存在用户目录，直接写普通 PVC 会导致密钥落盘且难以区分平台受管项与用户手工项；第三方 Plugin 与 Hook 会在容器内以 Worker 用户权限执行代码，必须防止平台库同步静默篡改运行中环境、或把“查看/安装”等同于“自动授予 Hook 信任”。

## 架构方案与职责边界

| 组件 / 所有者 | 负责（真源与规则） | 明确不负责（非目标） |
|---|---|---|
| `internal/controlplane/assembly/mcp` | stdio/HTTP 来源元数据、Secret 摘要、实例精确接受快照与成功写者平台名字范围、显式应用政策 | MCP 代理、SSE 转换、自动装依赖、OAuth 或接管手工条目 |
| `internal/controlplane/assembly/plugins` | 公共 Git/HTTPS/npm 来源与条目库（只读清单）、显式安装/启停/更新与 Hook 审阅编排 | 后台同步、维护第二份 Worker 插件期望态、独立 Hook 编辑器 |
| `workers/resident/` & `workers/ops-runtime/src/{mcp,plugins}` | `mcp-config` 内存卷重建、OMP literal 适配、受限 `plugins/{list,apply,review}` 与原生状态回读 | 经 IPC 传输明文 MCP 凭据、自动授予 Hook 信任、绕过原生锁并发写 |

## 关键设计选择与权衡

- **MCP 内存卷重建 + PVC 净基底**：接受摘要经 ConfigMap 下发、敏感 JSON 经实例 Secret 只读投影（单 Secret 最多保留当前与上一次接受两版以防写 Secret 与提交 DB 间崩溃丢旧版）；`/run/platform-mcp`（memory `emptyDir`）生成含受管 MCP 的原生配置，PVC 仅存不含平台 MCP 的 `.platform-mcp-base.*`。代价是原地手改原生链接目标不会持久化回 PVC 基底，换取明文凭据零落盘。
- **OMP 字面值安全适配**：原生 OMP discovery 默认展开 `${...}` 与 `!command`，资产构建脚本 `agents/omp/resident/adapt-mcp.mjs` 对平台受管条目强制关闭展开并启用 `envPolicy=literal` / `headerPolicy=origin-locked`，消除凭据命令注入与意外展开风险。
- **Plugin 生命周期与 Hook 信任解耦**：Codex 按原生市场更新，OMP 按精确 user-scope ID 更新；Hook 开关严格反映原生 `enabled`，信任独立绑定原生 `key/currentHash`，查看与取消零写入；源码读取受限或省略时明确标 `contentComplete=false`。不将 OMP 普通 extension 误判为 Hook。

## 不变量、安全与恢复边界

- **精确所有权与不覆盖手工项**：MCP 仅按成功写者记录的精确平台名字更新/移除，遇到手工同名项拒绝覆盖；`GET /v1/containers/{id}/mcp/native` 脱敏只读回读，不探测连接也不以文件一致或 Reload ACK 冒充工具可用。
- **状态分层与防自动重放**：Plugin 操作分别确认原生回读与普通状态落盘（`completed` / `partial` / `unknown`），MCP 与 Plugin 共用 Worker 原生写锁与 CP 环境操作锁，断连或 `unknown` 不自动重放；变更仅在新会话生效或按显式 Reload 策略处理。
- **恢复边界**：Pod 替换与 `release/wake` 依据实例已接受 MCP Secret/摘要与精确名字范围重建，不回读最新来源模板；原登记缺失失败关闭。Plugin 普通状态复用 `codex-home`/`omp-state`（不整体持久化 `.omp`），手工装在临时路径的依赖（如 `uvx` 缓存）不承诺跨 Pod 恢复。

## 代价、局限与重新评估条件

- **已接受代价**：MCP 凭据变更须经控制台/API 显式应用；升级 OMP 版本时必须复核 `adapt-mcp.mjs` 的原生源码适配；第三方 Plugin/Hook 仍运行在 Worker 用户权限下，无独立沙箱。
- **重新评估条件**：原生 Agent 提供稳定的凭据引用机制或会话级 MCP readiness 协议，或平台需要强隔离第三方插件执行环境时重新评估。

## 关联真源

- 契约：[control-plane.yaml](../../contracts/http/control-plane.yaml)、[worker-ops.schema.json](../../contracts/ipc/worker-ops.schema.json)
- 实现入口：`internal/controlplane/assembly/{mcp,plugins}/`、`internal/workercontract/mcpprojection/`、`workers/ops-runtime/src/{mcp,plugins}/`、`agents/omp/resident/adapt-mcp.mjs`
- 运维手册：[装配与外部集成运维](../operations/assembly-and-integrations.md#mcp-来源与显式应用)
