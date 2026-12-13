# AgentPlatform 子系统路由与高危不变量速查

按改动命中的目录查阅对应行，核对契约真源、不变量与最小验证命令。

## 一、本仓 5 类核心不变量（改动触及时必守住）

1. **状态分层不可混同**：`已保存 ≠ 已受理 ≠ 文件已交付 ≠ Reload 成功 ≠ 原生实际采用`；`资源 running ≠ 装配完成 ≠ 模型推理可用`。不以 Secret 写入或 Reload ACK 冒充原生已采用。
2. **单库原子事务、唯一环境锁与失败清理**：保持单 SQLite 原子受理事务与既有环境操作锁，不因分包拆开事务，不另建平行锁、队列或后台装配 reconciler。Secret/K8s 与 DB 非分布式事务，失败清理绝不误删已受理或不属于本次创建的资源。
3. **多租户与账号隔离**：列表查询先按 owner 过滤再分页；详情、日志、写入、原生操作及受理事务引用校验同 owner；管理 Bearer 与个人 cookie 上下文严格隔离；未映射旧资源不默认归管理员。
4. **普通恢复与显式更新语义分离**：普通恢复（`release/wake`、Pod 替换、orphan adopt）必须依据实例已保存的固定组合、快照、最后接受选择或可验证现场资源，不得读取最新模板/候选覆盖，不得补空卷或重新生成身份。显式更新首次受理须复核用户确认的目标候选及实例修订；已受理更新重放固定原目标，不追随更新后的候选。
5. **依赖方向与 CI 边界门禁**：领域包不导入 `internal/controlplane/adapters/*`；`internal/controlplane/native/*` 不导入 HTTP、SQLite、client-go 或完整环境对象；CP 不导入 `internal/gateway` 或 `internal/workerbridge` 服务端实现；`internal/workercontract/**` 仅允许依赖标准库、同目录定义与 `contracts/agent-run/v1`；**`k8s.io/*`（含测试）仅允许在 `internal/controlplane/adapters/kubernetes` 树内导入**（CI `scripts/check-k8s-imports.sh` 强制校验）；`cmd/llm-gateway` 不得导入 `internal/gateway` 外的 `internal/*`，Dockerfile `COPY` 源须落在 CI 过滤器根内（`scripts/check-image-inputs.sh`）。

## 二、按改动目录的子系统路由表

| 改动区域 | 真源与契约 | 专属注意点 | 最小验证建议 |
|---|---|---|---|
| Go 领域与跨域编排（`internal/controlplane/{environment,assembly,execution,agentrun,usecase,accounts}` 与 `internal/workercontract`，以 `docs/architecture/README.md` 为准） | `docs/architecture/README.md`、`contracts/agent-run/v1/{protocol,paseo}.md`、相关 ADR | 消费端定义窄接口，入口 `cmd/control-plane` 装配；HTTP adapter 只做传输与错误映射，业务规则归领域；严禁直接 import `k8s.io/*`（含测试） | 受影响包 `go test -count=1 ./internal/...`；涉及并发/锁在支持环境加 `-race`；有依赖变动跑 `bash scripts/check-k8s-imports.sh` |
| Kubernetes adapter（`internal/controlplane/adapters/kubernetes`） | `docs/architecture/README.md`、`deploy/baseline/README.md` | 仓库唯一允许直接 import `k8s.io/*`（含 client-go fake clientset 测试）的目录树；上层包经窄端口或 `k8stest` 测试；失败清理不误删已受理资源 | `go test -count=1 ./internal/controlplane/adapters/kubernetes/...` + `bash scripts/check-k8s-imports.sh` |
| SQLite 持久化与迁移（`internal/controlplane/adapters/sqlite`） | `internal/controlplane/adapters/sqlite/migrations` | SQL 全参数化；不改写已发布旧迁移；Up 失败 fail-closed；Down 不承诺无损回退数据，回退靠匹配备份 | `go test ./internal/controlplane/adapters/sqlite/...`，覆盖迁移前后读写与冲突路径 |
| HTTP 契约与服务端（`contracts/http/*.yaml`、`internal/controlplane/adapters/httpapi`、`internal/gateway`） | `control-plane.yaml`、`gateway.yaml`、`paseo-admission.yaml`、`worker-codex-terminal-activity.yaml` | 区分 CP 公共 API、网关管理、私有准入与终端契约。**仅 `control-plane.yaml` 触发 `web` 的 `npm run gen:api`**；改私有跨仓契约须注明对端配套版本与本侧验证范围 | 受影响 `httpapi` / `gateway` 包测试；改 `control-plane.yaml` 后在 `web` 跑 `npm run gen:api` + `npm run typecheck` |
| 前端控制台（`web/`） | `web/package.json`、`web/src/api/types.ts` | 业务归 `src/features/{environments,assembly,executions,gateway,runtime-assets}`；`src/api/types.ts` 禁止手改 | `cd web` 下跑定向 `npx vitest run <受影响测试>`、`npm run typecheck`；结构或构建改动跑 `npm run build` |
| TS 运维 runtime（`workers/ops-runtime/`） | `contracts/ipc/worker-ops.schema.json`、`internal/controlplane/adapters/workerops` | `strict: true` 不用 `as` 逃逸；**任何 `console.log` 污染 NDJSON stdout IPC，日志只走 `stderr`**；**新增测试文件须登记进 `package.json` 的 `test` 脚本**；`dist/` 不入库 | `cd workers/ops-runtime` 跑 `npm run typecheck` 及相关测试（或 `npm test`）；改 IPC schema 时同步核对 Go `workerops` 测试 |
| Worker Bridge（`cmd/worker-bridge`、`internal/workerbridge`、`internal/workercontract`） | `contracts/worker-bridge/{v2,workspace-read/v1}` 与测试向量 `vectors.json` | 存在平台构建标签差异，非 Linux 环境本地测试可能跳过 Linux 专属路径；改协议或向量须核对跨仓 Central 兼容 | 核对协议与 `vectors.json` 测试；Linux 专属路径标注本机是否实测或用 Linux/容器环境验证 |
| 常驻基座与终端（`workers/resident/`、`workers/resident/terminal/`、`agents/{codex,omp}/resident/`） | `workers/resident/README.md`、`deploy/baseline/README.md`、`docs/operations/resident-and-paseo.md`、`worker-codex-terminal-activity.yaml` | `terminal/` 无独立 npm scripts/tsconfig，测试归 Linux `internal/workerbridge` 与常驻冒烟；AP Custom 会话入口在 `agents/omp/resident/runner` 与 `internal/workercontract/customruntime`；区分「发布镜像」「登记候选」「已有实例显式更新」；改 `deploy/baseline/` 须写回归安排 | 脚本/语法检查、对应 `workers/resident/test/*` 冒烟；改 Dockerfile/镜像输入/lockfile 时跑 `bash scripts/check-image-inputs.sh` |
| Pi 临时执行（`agents/pi/execution/`、`internal/controlplane/execution/`、`cmd/execution-smoke/`） | `internal/controlplane/execution/protocol`、`agents/pi/execution/README.md` | 与 `workers/ops-runtime` 无关；停止、收集、交付状态不混用；Dockerfile 上下文即 `agents/pi/execution` | `cd agents/pi/execution && npm test`（镜像改动跑 `node test/image-smoke.mjs`）；Go 侧跑 `go test ./internal/controlplane/execution/...` |
