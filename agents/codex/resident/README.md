# Resident base 与 Codex 资产

常驻环境由两个独立镜像交付，不再构建或发布旧一体 `codex-worker`：

| 所有者 | 输入 | 镜像 / 职责 |
| --- | --- | --- |
| 公共层 | `workers/resident/Dockerfile`、`resident-start`、`supervisord.conf`、`worker-package*.json` | `resident-worker`：系统工具、Paseo、supervisor、公共 TS 运维 runtime |
| Codex | 本目录 `Dockerfile`、`export-agent-assets`、`worker-package*.json` | `codex-assets`：固定 Codex 程序与专属依赖 |
| 公共 TS 包 | `workers/ops-runtime/` | IPC 认证/诊断、Paseo 操作和 Codex catalog 激活；不拥有会话治理 |

两个 Dockerfile 的构建上下文均为**仓库根**。Paseo 依赖与锁仅归公共层，Codex 依赖与锁仅归专属层；本次移用原锁版本，不升级依赖。更新依赖时把对应 `worker-package*.json` 复制为标准 `package*.json`，正常运行 `npm install --package-lock-only` 后移回；镜像通过 `npm ci` 安装。

## 构建与真实组合冒烟

仓库根执行（不推送）：

```sh
docker build -f workers/resident/Dockerfile -t agent-platform/resident-worker:ci .
docker build -f agents/codex/resident/Dockerfile -t agent-platform/codex-assets:ci .
python3 workers/resident/test/image-smoke.py agent-platform/resident-worker:ci agent-platform/codex-assets:ci
```

`/opt/agent-assets/codex` 是完整 npm prefix，含 `node_modules` 及其相对 `.bin` 链接。资产入口 `/usr/local/bin/export-agent-assets TARGET_DIRECTORY` 只导出该目录内容，不拼接 rootfs。普通 Kubernetes init 将 emptyDir 挂到 `/opt/agents/codex` 并传入该路径；全部 init 成功后主容器挂同一程序目录。公共 PATH 包含 `/opt/agents/codex/node_modules/.bin`，外部 `codex` 命令、`/root/.codex` 配置/历史和 `/opt/agent-runtime` 路径不变。不在启动时联网装包。

组合冒烟实际运行资产镜像 init，把程序导出到临时 Docker volume，再由公共基座启动原生 Paseo/Codex 和运维 runtime。它验证错误 token 拒绝、正常认证 IPC、真实 `model/list`、catalog 激活及同 hash 重试；Paseo 重启时 IPC PID、主进程和可写层标记不变。只读程序卷模拟交付失败，同一启动链在 init 失败后不创建主容器。脚本始终清理临时容器和程序卷。

`workers/resident/test/smoke-worker.py` 同时执行 `/usr/local/bin/resident-start`，覆盖新目录、已有配置、有效/悬空用户链接和旧平台 Codex 链接；只迁移指向 `/etc/codex-config/config.toml` 的旧平台链接。Paseo 配置不覆盖已有文件/链接，身份文件不修改。真实启动仍由 supervisor 先校验 Secret-backed 身份，再启动 Paseo；不会生成替代身份。

## CI 与完整候选交付

- PR：任一公共基座、ops-runtime 或 Codex 资产输入变化，都构建两个独立镜像并跑实际组合冒烟；Pi execution 保持独立。
- main：各镜像按自己的输入独立构建，未变化者复用直接前驱的不可变 sha tag；全部发布完成后拉取本提交的基座/资产，运行组合冒烟。`main`/sha tag 本身不是可用候选。
- baseline tag：复用已完成的 main 产物，完整 retag 清单为 `control-plane resident-worker codex-assets llm-gateway-v2 pi-runtime`。任一 retag/pull/组合冒烟失败，不生成/上传候选，不改变上一登记。
- 只有上述步骤全部通过，CI 才交付 `resident-candidate-<baseline-tag>` artifact，内含 `resident-candidate.json`。同一 run 日志记录实际 pull digest 和组合运行证据。不得从部分存在的 tag 或不同批次手拼候选。

候选文件仅有一个完整对象：

```json
{
  "base": {"repository": "ghcr.io/lorelum/agent-platform/resident-worker", "tag": "baseline-vX.Y"},
  "agents": {"codex": {"repository": "ghcr.io/lorelum/agent-platform/codex-assets", "tag": "baseline-vX.Y"}}
}
```

下载**成功 release run** 的 artifact，将整个对象交给 #304 的受信原子登记入口；本 CI 不直接接触集群/控制面凭据。`image-smoke.py --candidate PATH` 只在组合成功后原子替换文件，失败保留已有文件；本地 `:ci` 冒烟文件不构成已发布候选。不可复用 release tag，不逐仓库读取 latest。不建设发布引擎、组合镜像或兼容矩阵。

候选登记不滚动旧实例；创建/显式整组更新的固定引用、running/released/Deployment 缺失旧记录事实核对、维护切换、原数据和身份恢复均归 #304。旧一体镜像不可能凭改记录转换为等价拆分资产；切换必须显式确认中断和程序变化。备份与迁移流程见 [运维手册](../../../docs/acceptance/ops-runbook.md)，架构边界见 [ADR 0029](../../../docs/adr/0029-multi-agent-resident-environment.md)。

## Catalog 与身份边界

显式 catalog 激活仍是文件 SHA-256 到位 → `supervisorctl restart paseo-daemon` → `paseo provider models codex --json --host 127.0.0.1:6767` 原生模型可见性确认。失败保留 Pod，不自动重建；重试仍会中断共享 Paseo 交互。

公共 supervisor 直接运行 Paseo 官方 `/opt/worker-deps/node_modules/@getpaseo/server/dist/scripts/supervisor-entrypoint.js`，保留 `--no-relay --no-inject-mcp --no-web-ui`。正常 SIGTERM 仅发给 PID-lock owner，20s 后以进程组兜底；不删 PID lock、不按端口杀进程。

普通数据保留边界见[常驻数据保留说明](../../../docs/acceptance/resident-data-retention.md)。程序卷可重建，不属于持久数据或备份；取消 agent 不删除其原数据。身份私钥仍以每实例 immutable Secret 为真源，普通初始化和程序交付均不写身份。
