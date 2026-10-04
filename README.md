# AgentPlatform

自托管 Agent 运行平台：Go 控制面负责 Kubernetes worker 资源生命周期、配置和运维；实际会话交互由 Paseo / 原生客户端直接访问 agent。入口为集群私有内网域 `*.agent.internal.lorelum.com`（RKE2 / ADR 0015），模型流量经集群内网关与中转接入。

## 布局

```
cmd/control-plane/     Go 运维 API、资源编排与 runtime 通道装配
cmd/llm-gateway/       Go 模型网关数据面与管理面
internal/config/      env 配置（fail-closed）
internal/http/        认证、containers/catalog/gateway 运维 API
internal/storage/     SQLite 资源元数据、catalog、审计与 goose 迁移
internal/runtime/     TCP 运维 IPC 通道；stdio 本地开发子进程管理
internal/lifecycle/   创建、独立 wake、release/restart/purge 与资源对拍
internal/k8s/         client-go 供给、保留资源恢复与归属校验
internal/gateway/     网关代理、配置与 Secret 热载
agent-runtime/        TS worker 运维 IPC、app-server 连接诊断与 catalog reload
ipc/                  NDJSON JSON-RPC v2（stdio/TCP）
openapi/              控制面与网关 HTTP 契约
web/                  React 运维控制台（容器、目录、网关；含登录和详情/编辑路由）
deploy/               worker/CP 镜像构建与密钥模板；静态 manifests 在 infra-gitops
```

## 架构

```
React 运维控制台 → Go control-plane → Kubernetes worker 生命周期
                              │ TCP NDJSON IPC :4600
                              ▼
                      TS worker 运维 runtime
                        ├─ app-server WS 连接诊断
                        └─ catalog 文件生效与受控进程重启
Paseo / 原生客户端 ───────────→ 原生 agent 会话（worker PVC 保存历史）
```

CP 不登记、不启动、不恢复 thread/turn/session。wake 只恢复已有 worker 的算力，异步 `released→creating→running`；running 表示 Kubernetes 就绪及运维 IPC 握手成功，不保证原生交互健康。`agent/status` 的 appServer 状态独立诊断。会话治理退出与历史决策边界见 [ADR 0018](docs/adr/0018-retire-cp-sessions.md)。

## 存储升级注意事项

迁移 `00008_retire_tasks.sql` 删除未接线的 `tasks` 表，仅在空表时自动执行。
若已有数据，迁移会以 `tasks_nonempty_requires_explicit_disposition` 报错并保留数据，控制面启动失败。
操作者应先备份数据库、核验数据用途并确认处置；只有确认可清除后，才显式清空 `tasks` 并重启控制面重试迁移。
独立的 `taskqueue` 表不在本次迁移范围内，若存在则原样保留；回退迁移仅恢复空 `tasks` 表，不恢复数据。

迁移 `00010_retire_sessions.sql` 不可逆删除 CP 会话元数据，不触碰原生历史/PVC。升级与配套回退遵循 [运维手册](docs/acceptance/ops-runbook.md#ipc-v2-与会话退役升级窗口)，不能将旧 CP 直接连接新 schema。

## 命令

- Go 测试：`go test ./...`
- Go 构建：`go build ./cmd/...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN）
- TS 运维 runtime：`cd agent-runtime && npm run typecheck / build`
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约源：`openapi/openapi.yaml`（HTTP，生成 web 类型目标）；`ipc/ipc.schema.json`（IPC）

## 部署

- control-plane 镜像：`deploy/platform/Dockerfile.control-plane`（静态 Go + distroless，生产默认 TCP；不携带 Node/agent-runtime）
- 本地 stdio 开发：先在 `agent-runtime/` 执行 `npm ci && npm run build`，再从仓库根运行 Go 控制面（配置本地 token/DB，不配置 K8s env）。Node 与 TS runtime 来自开发 checkout，不使用生产 CP 镜像。
- 基线部署见 [deploy/README.md](./deploy/README.md)

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。
