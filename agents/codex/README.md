# Codex worker

本目录拥有 Codex worker 镜像、进程配置、依赖锁与测试；与 [Pi](../pi/README.md) 按实际框架归属并列，不新增通用 runtime 框架。

- `Dockerfile`：构建上下文为**仓库根**；镜像名仍为 `codex-worker`。
- `supervisord.conf`：托管 codex app-server、Paseo 和运维 runtime。
- `worker-package*.json`：Codex/Paseo 镜像依赖，独立于 ops-runtime 的 npm 包。
- `ops-runtime/`：TS 运维 IPC、WS 诊断、catalog reload；不拥有 thread/turn/session 治理。
- `test/smoke-worker.py`：CI 在构建后的 worker 容器内执行既有进程/IPC 冒烟。

## 开发与验证

从仓库根执行：

```sh
cd agents/codex/ops-runtime
npm ci
npm run typecheck
npm run build
npm test
# 返回仓库根后，Go stdio 开发默认读取本目录的 dist/index.js
```

镜像构建及冒烟（仓库根；只构建、不推送）：

```sh
docker build -f agents/codex/Dockerfile -t agent-platform/codex-worker:ci .
docker run --rm -i --entrypoint python3 agent-platform/codex-worker:ci < agents/codex/test/smoke-worker.py
```

## 路径迁移与部署边界

原根目录 `agent-runtime/` → `agents/codex/ops-runtime/`；原 `deploy/baseline/` 中 Codex Dockerfile、supervisor、worker 依赖与 smoke 脚本迁至这里。历史 ADR/验收记录保留当时路径，可按此映射定位当前代码。包名、IPC 标识和容器内 `/opt/agent-runtime` 路径不变。

基线密钥/配置参照仍在 [deploy/baseline](../../deploy/baseline/README.md)；CP/网关镜像位于 `deploy/platform/`。发布仍走现有 CI 与不可复用 tag，worker 期望镜像通过 CP 的 `framework_images` 管理；本迁移不改发布、协议或生产配置。
