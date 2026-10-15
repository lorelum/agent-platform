# ADR 0023: 常驻 Codex 只经 Paseo 交互，catalog 失败保留 Pod

- **状态**：Proposed（#275 的产品边界已授权；本地 Linux/race 与真实镜像验证通过，集群 live 验收未完成）
- **日期**：2026-10-15
- **关联**：#275；`ipc/ipc.schema.json`、`openapi/openapi.yaml`
- **部分取代**：ADR 0002 的独立 Codex WebSocket 实例及运维依赖；ADR 0014 的双程序重启、WS 重连判据及自动全量重建兜底；ADR 0018 中为该判据保留的 WS observer/warmup。ADR 0018 的会话治理退出、原生历史归属、独立 wake 与资源恢复保护不变。

## 背景与选项

常驻交互（包括电脑端）已统一经 Paseo；独立 `:4500` 没有消费者，却仍被探针和 catalog 生效判据依赖。自动重建兜底会在配置失败或结果未知时丢失容器可写层。

考虑：

1. 保留独立实例作为验证器：验证的是另一个实例，不证明 Paseo 路径，且继续维持无消费者拓扑，否决。
2. 经 Paseo 对每个 agent reload：0.7.2 有此能力，但须枚举/逐个管理会话、处理部分失败，不符合 CP 不治理会话的边界，否决。
3. **Pod 内重启 Paseo，再经 Paseo 原生 provider 模型发现确认可见性**：复用既有 supervisor、IPC 和 catalog 文件；不加服务、队列、持久化状态或会话治理，选此最小路径，本地镜像验证通过，集群实测待验。

## 决策

- supervisord 直接管理 Paseo 官方 server `dist/scripts/supervisor-entrypoint.js`（绝对路径 `/opt/worker-deps/node_modules/@getpaseo/server/dist/scripts/supervisor-entrypoint.js`）和运维 runtime，不使用 CLI `daemon start --foreground` 的 spawnSync 包装。以 `PASEO_LISTEN=0.0.0.0:6767` 保持监听，三个 `--no-relay --no-inject-mcp --no-web-ui` 参数直接透传。删除独立 `codex-app-server` program、WS observer、4500 端口/探针、专用 token 启动依赖及 fuser 依赖；不能按进程名杀掉 Paseo 管理的 Codex stdio 实例。
- catalog 仅 Codex。激活只更新 owned ConfigMap（保留身份/资源验证），不调用通用资源对拍去修改 Pod 模板、Service 或副本数。通用资源修复、wake、镜像升级和用户显式重建保持独立。
- 新 IPC 方法 `agent/apply-codex-catalog`：等文件 SHA-256 匹配；执行 `supervisorctl -c /etc/supervisor/supervisord.conf restart paseo-daemon`；再以继承的 Secret 环境认证本地 Paseo，调用 `paseo provider models codex --json --host 127.0.0.1:6767`。只比较期望模型 ID 集合，成功结果必须携带期望 hash 和 `verification=paseo-model-list`。
- **证据有界**：文件 hash 是投影到位；supervisorctl 成功只是进程操作完成；Paseo 返回期望模型 ID 集合才是模型目录可见。它不证明每个 catalog 字段的运行时取值，不证明所有原生会话恢复或任务续跑。历史激活审计不补造新确认依据。若这一证据强度不足，须回报对齐，不私增测试会话或会话治理。
- 每次显式激活/重试均重启 Paseo；移除 worker 的上次 hash 成功缓存，避免 daemon 自行变化后错误短路。并发 worker 请求拒绝，不排队。操作前提示包括电脑端的交互中断，不承诺任务自动续跑。
- 文件等待超时不做进程操作；进程操作失败/超时表达失败或未知；进程命令成功但模型确认超时表达未知。均返回错误、保留现场，**绝不自动替换 Pod/容器**。旧 worker 不支持新方法或缺少确认依据同样 fail-closed。
- readiness 用 Paseo `/api/health:6767`；liveness 用独立 IPC `:4600`，正常 Paseo 重启窗口不触发容器重启。Paseo 的 `stopasgroup=false` 使正常 SIGTERM 只到持有 PID lock 的官方 supervisor owner，由其完成 graceful shutdown 和 10s 有界 worker 子树清理；保留 `stopwaitsecs=20`、`killasgroup=true` 超时兜底，不任意 kill 或删除 PID 文件规避锁。正常资源/镜像对拍同步迁移旧探针（忽略 API 默认计数），防止新镜像带旧 4500 探针。
- HTTP 保留既有异步受理/审计回读，新增可选 verification 区分新证据与历史记录。显式重建保留，提示可写层丢失及交互影响。无 DB 迁移，不改临时 execution、持久化体系或目录归属。

## 版本证据（非 live 验收）

2026-10-15 用 `npm pack` 获取以下发布包，SHA-512 与 `agents/codex/worker-package-lock.json` 的 integrity 对照；依赖未升级：

- [@getpaseo/cli 0.7.2](https://registry.npmjs.org/@getpaseo/cli/-/cli-0.7.2.tgz)：`dist/commands/daemon/reload.js` 只调用 `reloadDaemonConfig`；`dist/commands/agent/reload.js` 调用单 agent 的 `refreshAgent`；`dist/commands/provider/models.js` 调用 `listProviderModels`、错误拒绝、JSON 返回数组（id/model 等投影）；`dist/utils/client.js` 支持显式 host 和 PASEO_PASSWORD，`dist/output/json.js` 输出 result.data。
- [@getpaseo/server 0.7.2](https://registry.npmjs.org/@getpaseo/server/-/server-0.7.2.tgz)：`dist/server/server/agent/providers/codex-app-server-agent.js` 的 `fetchModelsFromAppServer` 经 Paseo 自建短生命周期 Codex stdio 子进程执行 initialize、model/list、config/read，finally dispose；`spawnAppServer` 使用 `codex app-server`，Linux detached。provider snapshot 是内存缓存，重启 daemon 后重新发现；不是直接读 catalog 文件后回声。
- CLI `dist/commands/daemon/local-daemon.js` 的 `startLocalDaemonForeground` 通过 `spawnSync` 启动官方 server supervisor。server 的 `package.json` 中 `npm start` 同样使用 `node dist/scripts/supervisor-entrypoint.js`。该入口以 `ownerPid=process.pid` acquire/heartbeat/release PID lock，将 `workerArgs` 原样透传；`dist/server/server/config.js` 读取 `PASEO_LISTEN`，`daemon-worker.js` 识别三个现有 `--no-*` 参数。因此直接托管的是官方入口，而非自制 launcher。
- 同包 `dist/scripts/supervisor.js` 的 worker termination grace 为 10000ms、超时执行进程树清理；`dist/server/server/bootstrap.js` 的 `/api/health` 仅返回 status/timestamp，因此不能充当新 catalog 已加载的证据。
- [@getpaseo/client 0.7.2](https://registry.npmjs.org/@getpaseo/client/-/client-0.7.2.tgz)：`dist/daemon-client.js` 提供 provider models/单 agent refresh 请求。无需由 CP 自建 WS client 或调用 session RPC。

真实镜像测试曾复现 CLI 前台包装层停止后 PID lock owner 残留，新实例无法启动；因此直接托管官方 owner 入口，而非仅增加停止预算。2026-10-15 重建镜像后，断网冒烟通过真实 IPC→supervisor→Paseo→Codex model/list 完成两次显式激活（含相同 hash 重试），确认旧 owner 退出、IPC PID/连接和可写层标记保留、4500 不监听。受影响 Go 包在 Linux 下的 race 测试、Linux Node 24 的 30 项 TS 测试及 control-plane 镜像 rootfs/SQLite 冒烟也通过。这些本地证据不替代集群 live 验收。

## 升级、回退与验收

1. 安排有交互中断提示的维护窗口；备份既有 DB 和原生 PVC，记录 Pod UID/container ID、可写层标记、workspace/历史/配对数据。发布仍按 ADR 0016；不复用镜像 tag，不修改已有 baseline manifests。
2. **先升级 CP**（去掉所有自动 fallback），维护窗口内暂停激活请求；其正常资源对拍可能迁移启动脚本/端口/探针，属于升级引起的 Pod 更换，不是 catalog 激活。再经 framework_images 显式升级 worker。升级本身不承诺保留可写层。
3. 新 CP + 旧 worker 调用新方法失败且不重建；新 CP + 新 worker 只做必要进程操作。确认镜像、模板和探针均已升级后开放激活。源码/局部测试不能替代此混版本实测。
4. **旧 CP 仍含 destructive fallback**：不能靠新 worker 保证旧 CP 的失败策略安全。禁止旧 CP + 新 worker 开放配置激活。回退需先停激活/停 CP，成套恢复匹配的 CP/worker 模板和镜像；保留 PVC/配对，不自动回滚 DB 绑定。无法满足该顺序时交维护者处理，不声称任意版本组合安全。
5. 镜像冒烟在 `--network none` 下用既有 baseline catalog 模板派生测试目录，经真实 IPC→supervisor→Paseo→Codex model/list 确认新模型可见，再对相同 hash 显式重试；两次均须返回确认成功、Paseo owner PID 更新且旧 owner 已退出。同时验证 4500 不监听、运维 IPC PID/连接、主 supervisord 与可写层标记保留，不能只检查 supervisord 父 PID。不用 wrapper 回声代替边界测试。
6. live 另验正常激活前后 Pod UID/container ID 不变、可写层标记保留、原生历史/workspace/配对完整，预期重启不触发 liveness，故障/超时均无 Pod 重建。当前未执行这些验收，不能据此勾选 #275。

## 后果

减少一个独立原生实例、一条 WS 运维连接与自动破坏性兜底。配置生效和资源重建不再互为降级；失败后需要用户显式重试或自行选择环境影响更大的重建。模型 ID 可见性不是全字段/全会话恢复保证；若验收需要更强证据，须在既定边界内验证可用性或报告具体缺口。
