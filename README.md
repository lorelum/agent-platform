# AgentPlatform

自托管 Agent 运行平台：Go 控制面负责 Kubernetes worker 资源生命周期、配置和运维；常驻会话交互统一经 Paseo（含电脑端）访问 agent。入口为集群私有内网域 `*.agent.internal.lorelum.com`（RKE2 / ADR 0015），模型流量经集群内网关与中转接入。

## 布局

```
cmd/control-plane/     Go 运维 API、资源编排与 runtime 通道装配
cmd/llm-gateway/       Go 模型网关数据面与管理面
internal/config/      env 配置（fail-closed）
internal/http/        认证、containers/catalog/gateway 运维 API
internal/storage/     SQLite 资源元数据、catalog、审计与 goose 迁移
internal/workerops/     TCP 运维 IPC 通道；stdio 本地开发子进程管理
internal/resident/   创建、独立 wake、release/restart/purge 与资源对拍
internal/k8s/         client-go 供给、保留资源恢复与归属校验
internal/gateway/     网关代理、配置与 Secret 热载
agents/codex/resident/ Codex 常驻镜像、依赖、supervisor 与冒烟
workers/ops-runtime/  公共 TS 运维 IPC 与明确隔离的 Codex 操作
agents/pi/execution/            Pi 镜像、launcher/wrapper、依赖与测试
ipc/                  NDJSON JSON-RPC v2（stdio/TCP）
openapi/              控制面与网关 HTTP 契约
web/                  React 运维控制台（容器、目录、网关；含登录和详情/编辑路由）
deploy/               CP/网关镜像构建、密钥模板与基线参照；静态 manifests 在 infra-gitops
```

## 架构

```
React 运维控制台 → Go control-plane → Kubernetes worker 生命周期
                              │ TCP NDJSON IPC :4600
                              ▼
                      TS worker 运维 runtime
                        ├─ 已认证 IPC 通道诊断
                        └─ Codex catalog 下发、Paseo 进程操作与模型可见性确认
Paseo 客户端 ─────→ Paseo daemon → 原生 agent 会话（worker PVC 保存历史）
```

CP 不登记、不启动、不恢复 thread/turn/session。wake 只恢复已有 worker 的算力，异步 `released→creating→running`；running 表示 Kubernetes 就绪及运维 IPC 握手成功，不保证原生交互健康。`agent/status` 仅报告已认证 IPC 连接，不表示原生交互健康。catalog 激活失败不自动重建 Pod；升级/回退边界见 [ADR 0023](docs/adr/0023-paseo-resident-catalog.md)。会话治理退出与历史决策边界见 [ADR 0018](docs/adr/0018-retire-cp-sessions.md)。

目录与依赖边界的目标及迁移对应见 [ADR 0024](docs/adr/0024-agent-module-boundaries.md)。该决策已确认；常驻与临时路径的实施和验收分别由 #279、#280 跟踪，不改变运行契约。

## 存储升级注意事项

迁移 8 删除未接线的空 `tasks` 表；若仍有数据需先备份、确认处置并显式清空。

迁移 `00010_retire_sessions.sql` 不可逆删除 CP 会话元数据，不触碰原生历史/PVC。升级与配套回退遵循 [运维手册](docs/acceptance/ops-runbook.md#ipc-v2-与会话退役升级窗口)，不能将旧 CP 直接连接新 schema。

## 命令

- Go 测试：`go test ./...`
- Go 构建：`go build ./cmd/...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN）
- TS 运维 runtime：`cd workers/ops-runtime && npm ci && npm run typecheck && npm run build && npm test`
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约源：`openapi/openapi.yaml`（HTTP，生成 web 类型目标）；`ipc/ipc.schema.json`（IPC）

## 部署

- control-plane 镜像：`deploy/platform/Dockerfile.control-plane`（静态 Go + distroless，生产默认 TCP；不携带 Node/agent-runtime）
- 本地 stdio 开发：先在 `workers/ops-runtime/` 执行 `npm ci && npm run build`，再从仓库根运行 Go 控制面（配置本地 token/DB，不配置 K8s env）。Node 与 TS runtime 来自开发 checkout，不使用生产 CP 镜像。
- 基线部署见 [deploy/README.md](./deploy/README.md)

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。

## 常驻环境保留边界

工作区、原生普通配置/历史与必要 Paseo 状态按实际挂载保留；平台必需工具来自镜像，非持久化路径的手装工具与临时配置不保证跨容器替换或释放/唤醒恢复。敏感认证材料仅以集群 Secret 为持久真源，不能以整个 HOME/PVC 保留代替隔离。现有初始化链接覆盖和原生私钥混存缺口分别见 #284、#285，尚未修复。

实际路径、初始化与保留矩阵见[常驻数据保留说明](docs/acceptance/resident-data-retention.md)，责任决策见 [ADR 0025](docs/adr/0025-resident-data-and-assets.md)。
