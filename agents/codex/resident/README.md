# Codex worker

本目录拥有 Codex worker 镜像、进程配置、依赖锁与测试；与 [Pi](../../pi/execution/README.md) 按实际框架归属并列，不新增通用 runtime 框架。

- `Dockerfile`：构建上下文为**仓库根**；镜像名仍为 `codex-worker`。
- `supervisord.conf`：直接托管 Paseo 官方 server supervisor 入口和运维 runtime，不经 CLI 的前台包装进程；所有常驻交互（含电脑端）走 Paseo，保留其原生 Codex stdio 子进程。
- `worker-package*.json`：Codex/Paseo 镜像依赖，独立于 ops-runtime 的 npm 包。
- 仓库根 `workers/ops-runtime/`：TS 运维 IPC 与 Codex catalog 激活；不拥有 thread/turn/session 治理。
- `test/smoke-worker.py`：CI 在构建后的 worker 容器内执行既有进程/IPC 冒烟。

## 开发与验证

从仓库根执行：

```sh
cd workers/ops-runtime
npm ci
npm run typecheck
npm run build
npm test
# 返回仓库根后，Go stdio 开发默认读取本目录的 dist/index.js
```

镜像构建及冒烟（仓库根；只构建、不推送）：

```sh
docker build -f agents/codex/resident/Dockerfile -t agent-platform/codex-worker:ci .
docker run --rm --network none -i --entrypoint python3 --mount type=bind,src="$(pwd)/internal/agents/codex/defaults/model-catalog.json",dst=/tmp/source-model-catalog.json,readonly agent-platform/codex-worker:ci < agents/codex/resident/test/smoke-worker.py
```

## 路径迁移与部署边界

原 `agents/codex/ops-runtime/` → `workers/ops-runtime/`；原 `agents/codex/` 中 Codex Dockerfile、supervisor、worker 依赖与 smoke 脚本迁至这里。历史 ADR/验收记录保留当时路径，可按此映射定位当前代码。包名、IPC 标识和容器内 `/opt/agent-runtime` 路径不变。

基线密钥/配置参照仍在 [deploy/baseline](../../../deploy/baseline/README.md)；CP/网关镜像位于 `deploy/platform/`。发布仍走现有 CI 与不可复用 tag，worker 期望镜像通过 CP 的 `framework_images` 管理；本迁移不改发布、协议或生产配置。

## Catalog 激活（#275）

配置激活只更新 owned ConfigMap，不修改 Deployment/Service。worker 等文件 SHA-256 匹配，
执行 `supervisorctl restart paseo-daemon`，再执行
`paseo provider models codex --json --host 127.0.0.1:6767`，确认期望模型 ID 集合可见。
三阶段证据分别是文件到位、进程命令完成、Paseo 原生 provider 模型可见；并不代表既有任务恢复。
失败/超时/旧 worker 不支持均保留 Pod，不自动重建。显式重试会再次中断所有 Paseo 交互。

Paseo 0.7.2 的托管入口是
`/opt/worker-deps/node_modules/@getpaseo/server/dist/scripts/supervisor-entrypoint.js`，
也是该 server 包的 `npm start` 入口。监听地址通过 `PASEO_LISTEN=0.0.0.0:6767`
传入，保留 `--no-relay --no-inject-mcp --no-web-ui`。`stopasgroup=false` 让正常
SIGTERM 只到持有 PID lock 的 Paseo supervisor，由其完成 graceful shutdown 和 10s
有界子树清理；20s 后保留 `killasgroup=true` 兜底，不删除 PID 文件或另行按端口杀进程。

镜像 smoke 验证真实链路及相同 hash 显式重试：每次旧 Paseo owner 退出，运维 IPC PID/连接和可写层标记保持，4500 不监听。集群 live 验收仍需独立执行。

升级与回退及版本源码证据见 [ADR 0023](../../../docs/adr/0023-paseo-resident-catalog.md)。

## Paseo 身份（#285）

平台为新建实例供给专属 immutable Secret，以只读文件挂到原生 `daemon-keypair.json`，普通状态继续用 PVC。平台启动入口只读校验实际身份输入，通过后 exec 官方 Paseo owner；不让解析失败进入原生重生写入路径。释放保留身份，恢复不重新生成；不修改 Paseo 源码或依赖包。已有实例须显式迁移，不能直接期待 reconcile 自动补挂载。步骤、失败边界和验证限制见[迁移手册](../../../docs/acceptance/paseo-identity.md)。
