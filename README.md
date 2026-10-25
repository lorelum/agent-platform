# AgentPlatform

自托管 Agent 运行平台：Go 控制面负责 Kubernetes worker 资源生命周期、配置和运维；常驻会话交互统一经 Paseo（含电脑端）访问 agent。入口为集群私有内网域 `*.agent.internal.lorelum.com`（RKE2 / ADR 0015），模型流量经集群内网关与中转接入。

## 布局

```
cmd/control-plane/     Go 运维 API、资源编排与 runtime 通道装配
cmd/llm-gateway/       Go 模型网关数据面与管理面
internal/config/      env 配置（fail-closed）
internal/http/        认证、containers/catalog/gateway 运维 API
internal/storage/     SQLite 资源元数据、catalog、审计与 goose 迁移
internal/agents/codex/ Codex 原生配置、catalog 准备与激活确认
internal/paseo/       公共 Paseo 配置语义与身份
internal/workerops/     TCP 运维 IPC 通道；stdio 本地开发子进程管理
internal/resident/    平台 desired、镜像/资源选择及原生配置组合；资源生命周期与对拍
internal/k8s/         已准备文件投射、client-go 供给、保留资源恢复与归属校验
internal/gateway/     网关代理、配置与 Secret 热载
workers/resident/      公共常驻基座、初始化、supervisor 与组合冒烟
agents/codex/resident/ Codex 独立程序资产、导出入口与专属依赖锁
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
                        ├─ 目标本地 Paseo 原生连接（paseo/client.ts）
                        └─ Codex 文件确认、按 cwd 刷新目录、顶层会话原生 reload
Paseo 客户端 ─────→ Paseo daemon → 原生 agent 会话（worker PVC 保存历史）
```

CP 不登记、不启动、不恢复 thread/turn/session。wake 只恢复已有 worker 的算力，异步 `released→creating→running`；running 表示 Kubernetes 就绪及运维 IPC 握手成功，不保证原生交互健康。`agent/status` 仅报告已认证 IPC 连接。catalog「应用并重载」是一次受限运维操作，不重启共享 Paseo/Pod、不自动换模或重放 turn；各阶段及逐会话结果分别报告，失败/未知不重建。操作期间不要并发创建、删除或归档会话；边界与升级/回退见 [ADR 0030](docs/adr/0030-targeted-codex-catalog-reload.md)。会话治理退出见 [ADR 0018](docs/adr/0018-retire-cp-sessions.md)。

目录与依赖边界的目标及迁移对应见 [ADR 0024](docs/adr/0024-agent-module-boundaries.md)。该决策已确认；常驻与临时路径的实施和验收分别由 #279、#280 跟踪，不改变运行契约。

配置所有权：Codex 模块只准备 `config.toml` 和 `model-catalog.json`；Paseo 模块拥有 daemon 默认配置与 hostname JSON 语义；resident 决定平台 hostname、组合原生结果和平台 desired；Kubernetes 只投射准备好的内容。纳管读回的原生 JSON 仍由对应所有者校验语法，平台 desired 仍由存储入口校验；失败不登记、不修改集群资源。catalog 激活须确认文件 SHA、原生目录模型 ID 和逐项 reload；这些确认不等于推理可用。

## 存储升级注意事项

迁移 8 删除未接线的空 `tasks` 表；若仍有数据需先备份、确认处置并显式清空。

迁移18为整组更新键新增原始 `ompConfigId` 选择身份；不改写历史迁移。无法证明请求选择的历史键拒绝重放（409），先核对当前固定目标与revision再决定是否发起新操作。回退前评估整个数据库版本与备份，不以在线降迁移代替恢复。

迁移 `00010_retire_sessions.sql` 不可逆删除 CP 会话元数据，不触碰原生历史/PVC。升级与配套回退遵循 [运维手册](docs/acceptance/ops-runbook.md#ipc-v2-与会话退役升级窗口)，不能将旧 CP 直接连接新 schema。

## 命令

- Go 测试：`go test ./...`
- Go 构建：`go build ./cmd/...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN）
- TS 运维 runtime：`cd workers/ops-runtime && npm ci && npm test`（test 已先执行一次 TypeScript build，包含类型检查）
- 常驻组合冒烟：`python workers/resident/test/image-smoke.py <base-image> <codex-assets-image> <omp-assets-image>`；真实原生请求验证 Codex/OMP 的定向刷新、分页、多 cwd、部分失败及独立新容器恢复。health/IPC 就绪不代表 provider 或推理成功。
  OMP 分页场景创建 201 条真实非目标会话，每批最多启动 4 个原生进程，检查后终止填充进程；验证跨页刷新与进程隔离，OMP 脚本总期限为 240 秒。
- 原生身份镜像验证：设置 `PASEO_IDENTITY_TEST_IMAGE=<base-image>`、`PASEO_IDENTITY_TEST_ASSETS_IMAGE=<codex-assets-image>` 后运行 `go test -v ./internal/paseo -run '^TestIdentityImage$' -count=1`；覆盖新身份、旧身份导入、只读挂载与重启/替换后的身份保留。未设置镜像时，普通 Go 测试会跳过此项。
- Go↔TS 子进程集成：先完成上述 TS 构建，再运行 Go 测试；CI 按此顺序只跑一次 Go/race。CI 缺 Node 或 dist 直接失败，本地缺构建时明确 skip，不代表集成通过。
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约源：`openapi/openapi.yaml`（HTTP，生成 web 类型目标）；`ipc/ipc.schema.json`（IPC）

## CI

PR 转为 Ready 后执行完整 CI；草稿和纯文档跳过。`verify` 共用 checkout/Node，执行 Go/race、TS、按输入过滤的 Pi wrapper、契约漂移和 web 构建，再按镜像输入决定构建范围；tag 保持仅 Go/TS 验证与发布验收。

自托管 runner 复用 Go 本地缓存与固定 BuildKit state，回收目标见 [BuildKit 配置](.github/buildkitd.toml)（GC 目标不是硬磁盘配额）；切回托管 runner 仍使用远端缓存。首次或缓存清空后仍会冷构建。

PR 未变化的常驻镜像仅复用该 PR base SHA 的成功 main CI 产物，并按解析出的 digest 拉取；基线无法验证或缺少 digest 时从当前源码构建，拉取失败不放行。任一常驻输入变化仍跑完整三镜像原生组合及身份验证；main/tag 完整冒烟不跳过，也不延长原生期限。

## 部署

- control-plane 镜像：`deploy/platform/Dockerfile.control-plane`（静态 Go + distroless，生产默认 TCP；不携带 Node/agent-runtime）
- 本地 stdio 开发：先在 `workers/ops-runtime/` 执行 `npm ci && npm run build`，再从仓库根运行 Go 控制面（配置本地 token/DB，不配置 K8s env）。Node 与 TS runtime 来自开发 checkout，不使用生产 CP 镜像。
- 基线部署见 [deploy/README.md](./deploy/README.md)

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。

## 常驻环境保留边界

工作区、普通配置与必要原生状态通过持久卷保留，敏感凭据以集群 Secret 为持久真源。平台必需工具来自镜像；非持久化路径的手装工具不保证跨容器替换或释放/唤醒保留。详见[常驻数据保留说明](docs/acceptance/resident-data-retention.md)。
