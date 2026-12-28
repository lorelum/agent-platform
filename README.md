# AgentPlatform

AgentPlatform 是部署在自己 Kubernetes 集群中的编码 Agent 平台。你可以在常驻 Worker 上跨设备使用 **Codex** 和 **OMP**，用 **Agent Run** 执行自动化任务，也可以通过 **AP Sandbox** 的 HTTP API 创建临时工作区、运行命令或原生 Agent CLI，按需导出文件。

| 你要做什么 | 使用方式 | 结果保存在何处 |
| --- | --- | --- |
| 在不同设备上继续开发 | [常驻 Worker 与 Paseo](docs/operations/resident-and-paseo.md) | 工作区与原生状态随持久卷保留，释放算力后可唤醒 |
| 通过 API、定时计划或事件触发自定义 Agent | [Agent Run](docs/getting-started/first-agent-run.md) | 控制面记录会话和每轮运行，Agent 通过 `save_result` 交付 Markdown |
| 在隔离环境中装工具、运行测试或评测 Agent | [AP Sandbox](docs/operations/sandbox.md) | 多轮命令共用同一临时工作区，调用方须在到期或删除前导出并保存文件 |

[文档导航](docs/README.md) · [自托管部署指南](docs/getting-started/self-hosting.md) · [首次自定义 Agent 指南](docs/getting-started/first-agent-run.md) · [快速开始](#快速开始) · [架构地图](docs/architecture/README.md)

---

## 为什么不直接使用本地 CLI

本地终端里的编码 Agent 适合单机即时交互，但在跨设备、长周期和自动化场景下很快会撞到边界：合上笔记本进程就断、换一台设备工作区不在、模型上游与凭据散落在每台机器、Skills/MCP/插件配置难以统一治理，也缺乏可追踪的 API 触发与结果落盘机制。

AgentPlatform 把这些工程边界收口到你自己的 Kubernetes 集群里：

- **关机不断线的常驻多 Agent 环境**：每个 Worker 采用「公共基座 + 独立 Agent 资产镜像（`ImageVolume` 只读挂载）」的固定组合与角色持久卷，当前已适配 **Codex** 与 **OMP** 并支持创建时按需选配，后续接入新 Agent 无需打成一体镜像；空闲时 **Release** 释放算力，随时 **Wake** 原地恢复工作区和原生状态。[数据保留边界](docs/operations/resident-and-paseo.md#常驻环境数据保留边界) · [多 Agent 设计（ADR 0029）](docs/adr/0029-multi-agent-resident-environment.md)
- **统一装配与隔离凭据**：通过控制面和内置 `llm-gateway-v2` 集中管理模型上游、GitHub/Lark 等外部连接、Skills、MCP、指令文件与插件，运行密钥留在集群 Secret 中不入库。
- **自定义 Agent 与自动化交付**：创建个人自定义 Agent 配置，按 API、定时计划或事件规则在每会话独立的工作目录（`/run/agent/work`，不挂载 `/workspace`；原生工作区工具在断网沙箱内执行）中运行，并通过 `save_result` 产出持久化的 Markdown 结果文件（当前由启用 AP Custom 的 OMP Worker 提供）。
- **从 API 启动，在 Paseo 续聊**：控制面持久记录每一轮 `conversation`、Run 与产物索引；启用配套 `paseo-central` 后，可以直接从 Paseo 客户端打开同一段对话继续工作。[会话契约](contracts/agent-run/v1/paseo.md)
- **AP Sandbox 临时工作区**：每个 Sandbox 使用一个独立 Pod。你可以上传项目、安装 CLI、分轮执行命令、读取日志和导出指定文件。默认无网，模型网关和公网出站分别授权。创建、上传或执行的响应丢失时，按原操作键查回结果，不要重发任务。

---

## 快速开始

### 路径 A：完整自托管部署（Kubernetes，推荐）

[`deploy/self-hosted/`](deploy/self-hosted/) 包含控制面（单副本 SQLite + PVC）、模型网关和可选的 Paseo Central。AP Sandbox 使用[单独的执行域清单](deploy/self-hosted/sandbox/)，不依赖常驻 Worker 或 Paseo。

1. 阅读并按步骤执行 [**自托管部署指南**](docs/getting-started/self-hosting.md)（包含 `ImageVolume` + 双 `subPath` 前置探测、离线 `accounts-init`、候选登记与创建 Worker）。
2. **常驻开发**：按[首次自定义 Agent Run 指南](docs/getting-started/first-agent-run.md)运行任务，验证 `Release → Wake` 后的工作区。
3. **临时执行**：按 [AP Sandbox 部署与接入指南](docs/operations/sandbox.md)配置模板、证书和 Caller 凭据。通过 `POST /v1/sandboxes` 创建工作区，等状态为 `ready` 再上传文件、执行命令。用 `GET /v1/sandboxes?state=ready` 查询当前调用方的就绪现场。

### 路径 B：本地试用控制台（无需 Kubernetes）

若只想先体验 Web 控制台、账号体系与配置管理界面，可以在本机启动控制面和前端。准备 Bash、Go（版本见 [go.mod](go.mod)）和 Node.js 24，在仓库根目录运行（首次初始化管理员密码为 12–72 个 UTF-8 字节）：

```bash
umask 077
export CONTROL_PLANE_DB="$(mktemp -d)/control-plane.db"
IFS= read -rsp '管理员密码: ' admin_password; echo
printf '%s\n' "$admin_password" | go run ./cmd/control-plane accounts-init --db "$CONTROL_PLANE_DB" --username admin
unset admin_password
CONTROL_PLANE_LISTEN=127.0.0.1:8090 go run ./cmd/control-plane
```

保持控制面运行，在另一个终端启动前端：

```bash
cd web
npm ci
npm run dev -- --host 127.0.0.1
```

打开 Vite 输出的本地地址，用 `admin` 和刚设置的密码登录即可。重启时沿用原 `CONTROL_PLANE_DB` 直接启动，首次初始化只需执行一次。

---

## 能力与前置依赖

| 能力 | 所需环境与依赖 | 说明 |
| --- | --- | --- |
| 本地启动控制台与账号管理 | Go、Node.js 24、SQLite | 仅验证控制面 API、账号与配置界面，不运行集群 Worker |
| 创建与管理常驻 Worker | Linux `amd64` Kubernetes（支持 `ImageVolume` + 双 `subPath` + `hostUsers: false` + 默认 `StorageClass`）、发布镜像与集群 Secret | 仓库提供官方最小自托管 Kustomize 套件（[`deploy/self-hosted/`](deploy/self-hosted/)）与 `bootstrap-certs.sh`；当前已适配 Codex、OMP 两种常驻 Agent，创建时可按需选配 |
| 运行自定义 Agent 与自动化 | 已启用 AP Custom 的常驻 Worker（当前基于 OMP）+ 模型接入 | 公开版本支持创建个人配置，默认提供原生工具与 `save_result`（Markdown 结果文件），不预置业务 Skill/MCP 或官方业务预设；运行在每会话独立的 `/run/agent/work` 沙箱内 |
| Paseo 原生交互与 API 续聊 | 配套适配版 `paseo-central` 镜像、集群内/私网连通性与 mTLS 证书 | **不支持直接对接未适配的 upstream Paseo**；发布的 `paseo-central` 镜像以 `SKIP_WEB_UI=true` 构建，仅提供客户端 `/ws` 接入与 Worker 路由（不含内置 Paseo Web UI）。无 Central 时，控制台、AP Sandbox 与 API 自定义 Agent Run 仍可独立运行 |
| AP Sandbox 临时隔离现场 | 独立 Sandbox 执行域、固定模板与 Caller 凭据 | 通过 Sandbox API 在独立 Pod 中操作工作区、执行命令并在线导出文件；默认无网，详见[部署与接入指南](docs/operations/sandbox.md) |

- **目标架构与拓扑**：当前发布镜像仅提供 **`linux/amd64`**；控制面为**单副本 SQLite（`replicas: 1`、`Recreate`）**，不支持多副本 HA。
- **`paseo-central` 镜像获取与本地复现**：本仓库通过 [deploy/paseo/source.env](deploy/paseo/source.env) 锁定适配版 Paseo 源码提交与 Node 基础镜像 digest，随平台版本一同推送至 `ghcr.io/lorelum/agent-platform/paseo-central:<tag>`；如需在本地复现与 CI 一致的构建：

```bash
bash deploy/paseo/fetch-source.sh deploy/paseo/source.env .paseo-src
set -a && . deploy/paseo/source.env && set +a
docker build --platform linux/amd64 \
  --build-arg "NODE_IMAGE=${PASEO_NODE_IMAGE}" \
  --build-arg SKIP_WEB_UI=true \
  --build-arg PASEO_WEB_UI_ENABLED=false \
  -f .paseo-src/docker/base/Dockerfile \
  -t paseo-central:local .paseo-src
```

---

## 它不是什么

为避免错误预期，以下边界需要提前了解：

- **不提供免费模型额度**：你需要接入自己的模型提供商 API Key 或内部兼容网关。
- **不是新的 Coding Agent SDK，也不替代原生编码 Agent 或客户端**：AgentPlatform 负责在自有集群中托管、装配、隔离、调度并持久化原生运行环境（当前已适配 Codex、OMP 与配套 Paseo 客户端）。
- **不是面向不受信任陌生人开放任意代码执行的公共多租户沙箱**：面向可信个人或团队自托管使用。
- **公开版本不包含私有业务预设**：平台保留完整的自定义 Agent 配置、权限、工具与 Skill/MCP 运行机制，但不内置业务 Skill、MCP 服务或企业预设。
- **本地快速开始不能创建 Worker**：完整运行需要满足 `ImageVolume` 与 `UserNamespacesSupport` 要求的 Linux `amd64` Kubernetes 集群。

---

## 架构概览

```mermaid
flowchart LR
  Web[Web 控制台 / API] --> CP[Go 控制面]
  CP -->|资源生命周期| K8s[Kubernetes]
  Caller[外部程序] -->|Sandbox HTTP API| CP
  CP -->|mTLS 文件与命令| Sandbox[AP Sandbox · 临时 Pod]
  Sandbox -->|按需授权| GW[LLM Gateway v2]
  CP -->|配置与运维 IPC| Ops[Worker 运维 runtime]
  CP -->|Agent Run| Bridge[Worker bridge]
  CP -->|模型路由管理| GW
  Client[Paseo 客户端] --> Central[Paseo Central]
  Central -->|原生交互| Bridge
  Central -->|AP 会话与续聊| CP
```

Paseo Central 负责客户端连接路由与 Host 交互；控制面持有账号、环境生命周期、配置装配、`conversation` / `Run` 记录与产物索引；常驻 Worker 持有工作区卷与实际 Agent 进程，重启或启动回执丢失时控制面按原 Run 查询恢复，避免重复派发 prompt。

在多 Agent 扩展上，公共基座（`workers/resident/`）与受限运维端（`workers/ops-runtime/`）不绑定单一 Agent，各 Agent 的独立程序资产与原生配置语义分别隔离在 `agents/<agent>/` 和 `internal/controlplane/native/<agent>`；当前常驻环境只适配了 **Codex** 与 **OMP**，新增 Agent 时沿同一边界补充资产镜像与原生适配即可，无需重写公共编排层。[架构地图](docs/architecture/README.md) · [原生边界（ADR 0024）](docs/adr/0024-agent-module-boundaries.md) · [Agent Run 协议](contracts/agent-run/v1/protocol.md)

---

## 文档与贡献

| 想了解什么 | 从这里开始 |
| --- | --- |
| 按目标查找项目文档与契约入口 | [文档导航](docs/README.md) |
| 从零在 Kubernetes 部署平台 | [自托管部署指南](docs/getting-started/self-hosting.md) · [部署目录入口](deploy/README.md) |
| 跑通第一次自定义 Agent Run 与持久化验证 | [首次自定义 Agent Run 指南](docs/getting-started/first-agent-run.md) |
| 创建临时工作区、执行命令、下载成果 | [AP Sandbox 接入指南](docs/operations/sandbox.md) · [API 与协议](contracts/sandbox/README.md) |
| 日常运维、候选登记、镜像验证与恢复 | [运维手册](docs/operations/ops-runbook.md) · [常驻镜像与组合冒烟](workers/resident/README.md) |
| 控制面数据库升级、回退与架构决策 | [控制面存储升级与恢复](docs/operations/storage-upgrades.md) · [架构决策（ADR）](docs/adr/) |
| 前端控制台开发与认证边界 | [运维控制台说明](web/README.md) |
| 代码约定、契约同步与测试入口 | [AGENTS.md](AGENTS.md) |
| 漏洞反馈与平台安全边界 | [安全策略](SECURITY.md) |

欢迎通过 [GitHub Issues](https://github.com/lorelum/agent-platform/issues) 报告问题或讨论改进。提交 PR 时请说明用户可观察到的变化及实际验证结果。

---

## 致谢

AgentPlatform 的构建离不开优秀的开源社区与上游项目，特别感谢以下项目及其贡献者：

- [**Paseo**](https://www.npmjs.com/package/@getpaseo/server)：提供客户端接入与远程 Agent 会话交互能力。
- [**E2B**](https://github.com/e2b-dev/E2B)：AP Sandbox 的临时工作区、命令执行与文件交互设计参考了 E2B 的开源实践。
- [**OpenAI Codex CLI**](https://github.com/openai/codex) 与 [**OMP**](https://www.npmjs.com/package/@oh-my-pi/pi-coding-agent)：提供常驻开发环境中的原生编码 Agent 运行时与 SDK 能力。
- [**a13n**](https://github.com/converge-ai-labs/agent-foundation)（`converge-ai-labs/agent-foundation`）：在自有基础设施上运行与管理 AI Agent 的开源实践与思路启发。

同时也感谢 [Bun](https://github.com/oven-sh/bun)、[GitHub CLI](https://github.com/cli/cli)、[Lark CLI](https://github.com/larksuite/cli) 等底层运行时与工具项目。完整上游许可证与再分发声明见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。

---

## 许可证

[Apache License 2.0](LICENSE) · [第三方软件与再分发声明](THIRD_PARTY_NOTICES.md)
