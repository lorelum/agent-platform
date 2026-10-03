# AgentPlatform

自托管 Agent 运行平台：在 Kubernetes 集群中以容器运行 codex / pi 等 coding agent，由控制面（control-plane）统一负责生命周期调度与会话交互；入口为集群私有内网域 `*.agent.internal.lorelum.com`（RKE2 / ADR 0015），模型流量经集群内中转（newapi）接入。

> 当前状态：Go 化框架完成（混合架构：Go 编排面 + TS 会话面，ADR 0001）。仓库为 Go 结构 + agent-runtime（TS 会话面）。`deploy/` 是已验证的部署基线（见 [deploy/README.md](./deploy/README.md)）。

## 布局

```
cmd/
  control-plane/        Go 编排面主进程入口（HTTP + TS runtime 子进程管理）
agent-runtime/          TS 会话面（node 子进程：codex app-server 会话 + IPC）
internal/
  config/              配置（env 加载，fail-closed）
  http/                HTTP 层：探针 / 认证 / /v1 containers / sessions API
  storage/             SQLite（modernc 纯 Go）+ goose 迁移（控制面元数据）
  runtime/             TS 子进程管理（spawn/supervisor 崩溃重启/NDJSON IPC）
  session/             会话编排（session/start/steer/interrupt + 状态机落 storage）
  taskqueue/           目录占位（无队列能力，是否保留待 pi 适配方案确定）
  lifecycle/           生命周期编排接口骨架（create/start/stop/recycle）
  k8s/                 k8s 交互接口骨架（list/watch/apply/delete）
ipc/                    IPC 契约（Go↔TS NDJSON JSON-RPC schema）
openapi/               HTTP 契约唯一事实源
web/                    前端 OpenAPI 类型生成目标
deploy/                baseline/（密钥脚本+worker 镜像构建线）+ platform/（CP 镜像构建线；静态面含网关已移库 infra-gitops，ADR 0016）
docs/adr/              架构决策记录
```

## 架构（ADR 0001 混合架构）

```
Go control-plane（编排面）：agent 生老病死/调度/状态/API/存储
   │  NDJSON stdio JSON-RPC（ipc/ 契约）
   ▼
TS agent-runtime 子进程（会话面）：codex app-server 会话（steer/interrupt）
```

- **Go = 编排面**：生命周期/调度/状态（SQLite authoritative）/API/存储
- **TS = 会话面**：codex 会话（app-server 常驻）+ 未来 MCP
- 当前 codex 会话交互由 TS 会话面承接；pi 尚未适配，其任务/会话模式与是否需要队列由实际适配方案确定
- 密钥边界（AP-11）：模型 key/上游地址走 llm-gateway，仓库零明文密文

## 存储升级注意事项

迁移 `00008_retire_tasks.sql` 删除未接线的 `tasks` 表，仅在空表时自动执行。
若已有数据，迁移会以 `tasks_nonempty_requires_explicit_disposition` 报错并保留数据，控制面启动失败。
操作者应先备份数据库、核验数据用途并确认处置；只有确认可清除后，才显式清空 `tasks` 并重启控制面重试迁移。
独立的 `taskqueue` 表不在本次迁移范围内，若存在则原样保留；回退迁移仅恢复空 `tasks` 表，不恢复数据。

## 命令

- Go 测试：`go test ./...`
- Go 构建：`go build ./cmd/...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN）
- TS 会话面：`cd agent-runtime && npm run typecheck / build`
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约源：`openapi/openapi.yaml`（HTTP，生成 web 类型目标）；`ipc/ipc.schema.json`（IPC）

## 部署

- control-plane 镜像：`deploy/platform/Dockerfile.control-plane`（静态 Go + distroless，生产默认 TCP；不携带 Node/agent-runtime）
- 本地 stdio 开发：先在 `agent-runtime/` 执行 `npm ci && npm run build`，再从仓库根运行 Go 控制面（配置本地 token/DB，不配置 K8s env）。Node 与 TS runtime 来自开发 checkout，不使用生产 CP 镜像。
- 基线部署见 [deploy/README.md](./deploy/README.md)

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。
