# AgentPlatform

AgentPlatform 是运行在 Kubernetes 上的自托管编码 Agent 平台。你可以为 Codex 和 OMP 创建保留工作区的常驻环境，通过 Paseo 交互。你也可以通过 API 发起一次 OMP Run，再从 Paseo 打开同一段对话继续工作。

[本地快速开始](#本地快速开始) · [部署说明](deploy/README.md) · [架构地图](docs/architecture/README.md)

## 可以用它做什么

- **保留开发环境。** 为常驻 Worker 选择固定的基座和 Agent 镜像，按需应用 Skills、MCP 和配置。释放算力后再唤醒，工作区和受支持的原生状态随持久卷保留。[数据保留范围](docs/operations/resident-and-paseo.md#常驻环境数据保留边界)
- **管理自定义 Agent。** 新建 Worker 时在 OMP 旁勾选 Custom；创建后，从「配置与接入 → 自定义 Agent」创建并分配个人配置（公开版本默认不内置业务预设）。分配不重装资源，也不启动任务。在配置详情的「自动化」安排任务，按计划或事件规则查看触发记录、文本结果与通过 `save_result` 交付的 Markdown 结果文件。
- **从 API 开始，在 Paseo 续聊。** API 返回会话和 Run 标识，控制面记录每一轮，Worker 执行 OMP 并保存上下文。连接已启用该能力的 Paseo Central 后，可以在对应 Host 查看记录、继续对话。[会话契约](contracts/agent-run/v1/paseo.md)
- **运行临时任务。** 选择已准入的任务环境和运行时，通过执行 API 创建独立 Pod，交付输入并收集输出。[执行 API](contracts/http/control-plane.yaml)

## 能力与前置依赖

| 能力 | 所需环境与依赖 | 说明 |
| --- | --- | --- |
| 本地启动控制台与账号管理 | Go、Node.js 24、SQLite | 仅验证控制面 API、账号和配置管理界面，不运行集群 Worker |
| 创建与管理常驻 Worker | Kubernetes 集群、PVC、发布镜像组合与集群 Secret | 仓库提供镜像构建文件、Secret 模板与基线验证脚本，静态部署清单需自行准备或由 GitOps 管理 |
| 运行自定义 Agent 与自动化 | 已启用 Custom 的常驻 OMP Worker + 模型接入 | 公开版本支持创建个人配置，默认提供原生工具与 `save_result`（Markdown 结果文件）；支持通过自定义运行时目录扩展 Skill 与 MCP，不预置业务能力 |
| Paseo 原生交互与 API 续聊 | 配套适配版 `paseo-central` 镜像、私网连通性与 mTLS 证书 | **不支持直接对接未适配的 upstream Paseo**；无 Central 时，控制台、临时任务与 API 发起的自定义 Agent Run 仍可独立运行 |

- **`paseo-central` 获取方式**：本仓库通过 [deploy/paseo/source.env](deploy/paseo/source.env) 锁定适配版 Paseo 源码提交与 Node 基础镜像 digest，CI 构建并与其余平台镜像使用同一发布版本标签推送至 `ghcr.io/lorelum/agent-platform/paseo-central:<tag>`；如需在本地复现与 CI 一致的构建，可执行：

```bash
bash deploy/paseo/fetch-source.sh deploy/paseo/source.env .paseo-src
set -a && . deploy/paseo/source.env && set +a
docker build --platform linux/amd64 --build-arg "NODE_IMAGE=${PASEO_NODE_IMAGE}" --build-arg SKIP_WEB_UI=true --build-arg PASEO_WEB_UI_ENABLED=false -f .paseo-src/docker/base/Dockerfile -t paseo-central:local .paseo-src
```

- **目标架构**：当前发布镜像仅提供 `linux/amd64`。

## 本地快速开始

以下步骤在本机启动控制面和 Web 控制台。准备 Bash、Go（版本见 [go.mod](go.mod)）和 Node.js 24，在仓库根目录运行。使用全新的 SQLite 数据库初始化第一个管理员，密码为 12–72 个 UTF-8 字节。

```bash
umask 077
export CONTROL_PLANE_DB="$(mktemp -d)/control-plane.db"
IFS= read -rsp '管理员密码: ' admin_password; echo
printf '%s\n' "$admin_password" | go run ./cmd/control-plane accounts-init --db "$CONTROL_PLANE_DB" --username admin
unset admin_password
CONTROL_PLANE_LISTEN=127.0.0.1:8090 go run ./cmd/control-plane
```

保持控制面运行，在另一个终端从仓库根目录启动前端：

```bash
cd web
npm ci
npm run dev -- --host 127.0.0.1
```

打开 Vite 输出的本地地址，用 `admin` 和刚设置的密码登录。能进入控制台即完成本地试用。Vite 将 `/v1` 请求转发到 `127.0.0.1:8090`。重启时沿用原 `CONTROL_PLANE_DB` 并直接启动服务，首次初始化只需执行一次。

## 在集群运行 Worker

创建 Worker 需要可用的 Kubernetes 集群、可拉取的发布镜像、持久卷和对应的集群 Secret。通过 Paseo 访问常驻 Worker 还需要配套的 Central、私网连通性和证书。仓库提供镜像构建文件、Secret 模板和基线验证脚本。生产静态清单由独立的 GitOps 仓库与 Flux 管理。[部署目录和基线入口](deploy/README.md) · [运维、升级与恢复](docs/operations/ops-runbook.md)

```mermaid
flowchart LR
  Web[Web 控制台 / API] --> CP[Go 控制面]
  CP -->|资源生命周期| K8s[Kubernetes]
  CP -->|配置与运维 IPC| Ops[Worker 运维 runtime]
  CP -->|Agent Run| Bridge[Worker bridge]
  Client[Paseo 客户端] --> Central[Paseo Central]
  Central -->|原生交互| Bridge
  Central -->|AP 会话与续聊| CP
```

Paseo Central 持有 Host、工作区和客户端展示记录。对于 AP 自定义会话，控制面保存 conversation、Run 与有序交互记录，Worker 持有实际 SDK 进程和历史。启动回执丢失时，控制面查询原 Run，避免重复发送 prompt。[架构与所有权](docs/architecture/README.md) · [Agent Run 协议](contracts/agent-run/v1/protocol.md)

## 文档与贡献

| 想了解什么 | 从这里开始 |
| --- | --- |
| 配置 Skills、MCP、Plugin，或查看常驻镜像验证、证明复用与候选登记 | [运维手册](docs/operations/ops-runbook.md) · [常驻镜像与组合冒烟](workers/resident/README.md) |
| 升级已有实例或评估回退 | [控制面存储升级与恢复](docs/operations/storage-upgrades.md) · [架构决策](docs/adr/) |
| 前端控制台开发与认证边界 | [运维控制台说明](web/README.md) |
| 修改代码、契约与验证入口 | [开发约定、契约和测试入口](AGENTS.md) |
| 漏洞反馈与平台安全边界 | [安全策略](SECURITY.md) |

欢迎通过 [GitHub Issues](https://github.com/lorelum/agent-platform/issues) 报告问题或讨论改进。提交 PR 时请说明用户能观察到的变化和验证结果。

## 许可证

[Apache License 2.0](LICENSE) · [第三方软件与再分发声明](THIRD_PARTY_NOTICES.md)
