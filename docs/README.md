# AgentPlatform 文档导航

本仓库文档按 **「了解与部署 → 当前契约与架构 → 运维与恢复 → 架构决策历史 → 开发与安全」** 分层组织。日常使用、排障与二次开发请以**当前契约、代码与运行测试**为准，不要从过时或已被取代的 ADR 推断当前行为。

---

## 如何了解和使用这个项目

| 你的目标 | 推荐阅读顺序 |
| --- | --- |
| **了解项目定位与能力边界** | [项目首页 README](../README.md) → [架构地图](architecture/README.md) |
| **本地快速启动 Web 控制台体验界面（无需 Kubernetes）** | [本地试用控制台](../README.md#路径-b本地试用控制台无需-kubernetes) |
| **在自己的 Kubernetes 集群从零部署并跑通首次任务** | [自托管部署指南](getting-started/self-hosting.md) → [首次自定义 Agent Run 指南](getting-started/first-agent-run.md) |
| **已有集群升级、候选登记、账号/证书运维或故障恢复** | [运维总入口](operations/ops-runbook.md) → 对应专题手册（见下方） |
| **修改代码、同步 API/IPC 契约或提交 PR** | [开发约定与验证入口](../AGENTS.md) → 对应契约文件 → [架构地图](architecture/README.md) |

---

## 1. 部署与上手（Getting Started）

按顺序阅读即可完成部署并跑通第一条端到端链路：

- [自托管部署指南（Kubernetes）](getting-started/self-hosting.md)：官方唯一支持的自托管路径（Linux `amd64`、`ImageVolume` + 双 `subPath` 前置探测、[`deploy/self-hosted/`](../deploy/self-hosted/) Kustomize 清单、独立 mTLS 证书引导、离线 `accounts-init`、`resident-candidate.json` 登记与 Worker 创建）。
- [首次自定义 Agent Run 指南](getting-started/first-agent-run.md)：厘清 Paseo 原生交互会话（`/workspace`）与 `ap-custom/v2` 自定义 Agent 沙箱（`/run/agent/work`）的边界，完成个人配置创建、分配、`POST /v1/agent-runs` 调用、Markdown 结果下载与 `Release → Wake` 持久化核验。
- [部署目录说明](../deploy/README.md)：区分 [`deploy/self-hosted/`](../deploy/self-hosted/) 官方自托管套件、`deploy/paseo/` 适配版 Central 源码固定与冒烟脚本、以及 `deploy/baseline/` 已验证基线目录的职责边界。

---

## 2. 当前权威契约与系统架构（Contracts & Architecture）

描述系统当前的模块所有权、通信协议与接口规范：

- [架构地图](architecture/README.md)：模块划分、状态所有权与控制面 / 网关 / Worker / Paseo Central 数据流。
- [控制面 HTTP OpenAPI](../contracts/http/control-plane.yaml) 与 [统一 HTTP 错误契约](http-error-contract.md)：控制台与管理 API 真源（`web/src/api/types.ts` 由该文件生成）。
- [LLM 网关 HTTP OpenAPI](../contracts/http/gateway.yaml)：网关数据面、管理面与执行面独立契约。
- [Worker 运维 IPC Schema](../contracts/ipc/worker-ops.schema.json)：Go 控制面与 Worker 内 TS `ops-runtime` 的 NDJSON 协议真源。
- [Paseo Central ↔ Worker Bridge 协议](../contracts/worker-bridge/v2/protocol.md) 与 [工作区读取协议](../contracts/worker-bridge/workspace-read/v1/protocol.md)：常驻 Worker 受认证连接、角色鉴权与 Pod 身份边界。
- [CP ↔ Worker Agent Run 协议](../contracts/agent-run/v1/protocol.md) 与 [Central ↔ AP 会话契约](../contracts/agent-run/v1/paseo.md)：`ap-custom/v2` Run 派发、幂等恢复、附件交付与 Paseo 续聊规范。

---

## 3. 运维、升级与恢复手册（Operations）

面向集群管理员的日常操作、故障恢复与升级规范：

- [运维总入口](operations/ops-runbook.md)：镜像发布证明、候选登记、平台更新与常用操作索引。
- [账号与资源归属运维](operations/accounts-and-access.md)：离线 `accounts-init` / `accounts-recover`、账号归属与管理自动化 Bearer 边界。
- [常驻环境与 Paseo 运维](operations/resident-and-paseo.md)：常驻 Worker 数据保留边界、AP Custom 约束、mTLS 信任根与证书轮换注意事项。
- [配置装配与外部连接运维](operations/assembly-and-integrations.md)：Skills、MCP、指令文件、原生插件及 GitHub / 外部连接装配边界。
- [AP Sandbox 部署与接入](operations/sandbox.md)：模板、网络授权、工作区生命周期、命令执行和文件交付。[HTTP 与内部协议](../contracts/sandbox/README.md)
- [网关运维](operations/gateway-and-executions.md)：模型上游、临时授权、维护窗口与升级检查。
- [控制面存储升级与恢复](operations/storage-upgrades.md)：SQLite 单写者迁移路径、版本升级数据兼容与卷/Secret 恢复边界。

---

## 4. 架构决策记录（ADRs）

- [ADR 索引](adr/README.md)：记录关键架构取舍的背景、约束与取代关系（Supersession）。阅读时请核对状态标记，已取代或历史阶段的 ADR 仅用于理解演进脉络，不直接代表当前实现。

---

## 5. 开发、安全与合规入口（Development & Governance）

- [AGENTS.md](../AGENTS.md)：仓库代码职责入口、契约同步要求、验证命令与工程红线。
- [常驻镜像与组合冒烟](../workers/resident/README.md)：常驻三镜像组合验证、身份回归与本地冒烟方式。
- [Web 控制台开发说明](../web/README.md)：前端工程结构、OpenAPI 类型生成与会话认证边界。
- [安全策略](../SECURITY.md)：漏洞私下报告渠道与平台安全信任边界。
- [第三方软件与再分发声明](../THIRD_PARTY_NOTICES.md)：各容器镜像内随附的第三方许可证清单与路径说明。
