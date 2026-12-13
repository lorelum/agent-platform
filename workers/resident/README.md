# Resident 基座与 Codex / OMP 资产

常驻环境由公共基座和各 Agent 的固定程序资产独立交付（旧一体式 `codex-worker` 已退役），默认组合同时包含 Codex 与 OMP：

| 所有者 | 输入 | 镜像 / 职责 |
| --- | --- | --- |
| 公共基座 | `workers/resident/Dockerfile`、`resident-start`、`supervisord*.conf`、`terminal/` | `resident-worker`：Worker Bridge（mTLS `:4601` / 终端 `:4602`）、系统工具（`gh`、`lark-cli` 等）与 TS 运维 runtime（TCP IPC `:4600`） |
| Codex 资产 | `agents/codex/resident/`（`Dockerfile`、`export-agent-assets`、`package*.json`） | `codex-assets`：锁版 Codex 程序与专属依赖（版本见该目录 `package.json`） |
| OMP 资产 | `agents/omp/resident/`（`Dockerfile`、`export-agent-assets`、`package*.json`、MCP 适配与 `runner/`） | `omp-assets`：锁版原生 OMP CLI 与 SDK、固定 Bun、AP Agent Run 入口 |
| 公共 TS 包 | `workers/ops-runtime/` | 受限运维执行端（IPC 认证/诊断、经 Central 的定向 Reload、Codex/OMP 配置、Skills、指令、MCP、Plugin、Lark）；不拥有会话治理 |

三个 Dockerfile 均从仓库根目录构建。`workers/resident/terminal/` 为内嵌到基座镜像的终端构建输入（无独立 npm test/build 脚本，相关协议见 [paseo-admission.yaml](../../contracts/http/paseo-admission.yaml) 与 [worker-codex-terminal-activity.yaml](../../contracts/http/worker-codex-terminal-activity.yaml)）。

## 本地构建与组合冒烟

在仓库根目录执行（不推送镜像）：

```sh
docker build -f workers/resident/Dockerfile -t agent-platform/resident-worker:ci .
docker build -f agents/codex/resident/Dockerfile -t agent-platform/codex-assets:ci .
docker build -f agents/omp/resident/Dockerfile -t agent-platform/omp-assets:ci .
python3 workers/resident/test/image-smoke.py \
  agent-platform/resident-worker:ci \
  agent-platform/codex-assets:ci \
  agent-platform/omp-assets:ci
```

### 资产挂载与目录布局

- **Codex**：`codex-assets` 的 `/opt/agent-assets/codex` 为完整 npm prefix；Kubernetes 通过 `codex-assets` initContainer 将其导出到 `emptyDir`（`/opt/agents/codex`），主容器只读挂载。
- **OMP**：新实例通过 Kubernetes 只读 `image` 卷挂载 `omp-assets`（`subPath: opt/agent-assets/omp` 到 `/opt/agents/omp`，PATH 提供 `bin/omp` 与 `bin/bun`）；启用 AP Custom 且固定组合包含 `ompCustomImageVolumeVersion: "1"` 时，同一只读 `image` 卷以第二个非嵌套 `subPath`（`opt/agent-assets/omp-custom/runner` 到 `/opt/agents/omp-custom/runner`）零复制挂载 Custom runner，已有复制布局 Deployment 在镜像更新前保持原布局；原生 `config.yml`/`models.yml` 链接到只读 `/etc/omp-config` 投影，持久状态链接到 `/var/lib/omp-state`。
- **MCP 与用户指令**：MCP 敏感文件由 `mcp-config` 校验 Secret 投影摘要后在内存 `emptyDir` 生成，Codex 普通卷只保留不含平台 MCP 的基础配置；Codex 用户指令留在 `/root/.codex/AGENTS.md`，OMP 链接到 `/var/lib/omp-state/instructions/AGENTS.md`。恢复与边界详见[装配与外部集成运维](../../docs/operations/assembly-and-integrations.md)。

### 专项冒烟脚本

- `workers/resident/test/image-smoke.py`：默认 4 路并行验证发布基座与资产组合（`plugins`、`connectors`、发布布局与 Worker Bridge、离线 Paseo 协议夹具与恢复；加 `--identity` 额外校验身份保留）。离线 Paseo daemon 仅存在于 `workers/resident/test/paseo-fixture/`，不属于生产镜像。
- `workers/resident/test/resident-init-smoke.py`：在生产基座验证 `resident-start` 初始化与旧平台链接迁移。
- `workers/resident/test/instructions-smoke.py`：使用 loopback 模型夹具验证 HTTP → 认证 IPC → 原生用户/项目指令注入与恢复（不验证真实 LLM）。
- `workers/resident/test/bridge-image-smoke.sh`：验证 Worker Bridge mTLS、原生 OMP/Codex 进程启停与独立 Agent Run。

## CI 与完整候选交付

- **PR**：按镜像输入分别构建变化镜像，未变化者仅可复用 PR base SHA 已验证 main CI 的 digest；按风险运行组合、身份与深度插件回归。Pi execution 保持独立。
- **main**：为实际发布的常驻三镜像取得核心组合证据（插件风险改动含深度插件回归）；输入与范围匹配直接前驱时可复用证明。`main` / `sha-*` tag 本身不是可用候选。
- **baseline tag**：完整 retag 清单为 `control-plane resident-worker codex-assets omp-assets llm-gateway-v2 pi-runtime`。核对同一提交的 main 证明或完成复跑后，交付 `resident-candidate-<baseline-tag>` artifact（内含 `resident-candidate.json`）。详细规则见[常驻镜像 CI 与发布证明](../../docs/operations/resident-and-paseo.md#常驻镜像-ci-与发布证明)。

候选文件结构示例（占位镜像地址）：

```json
{
  "base": {"repository": "ghcr.io/<org>/agent-platform/resident-worker", "tag": "baseline-vX.Y"},
  "agents": {
    "codex": {"repository": "ghcr.io/<org>/agent-platform/codex-assets", "tag": "baseline-vX.Y"},
    "omp": {"repository": "ghcr.io/<org>/agent-platform/omp-assets", "tag": "baseline-vX.Y"}
  },
  "ghVersion": "2.97.0",
  "mcpVersion": "1",
  "larkVersion": "1.0.99",
  "pluginInstallVersion": "1",
  "workerTerminalVersion": "1",
  "workerSkillsVersion": "1",
  "ompCustomImageVolumeVersion": "1"
}
```

管理员下载成功发布的 `resident-candidate.json` 原样登记。候选登记不滚动旧实例，新建环境固定所选候选，已有实例通过显式整组更新切换。架构边界见 [ADR 0029](../../docs/adr/0029-multi-agent-resident-environment.md)。

## 运行时与数据边界

- 生产基座 `supervisord` 托管 `worker-bridge` 与 `agent-runtime`，不包含容器内独立 Paseo daemon。
- 显式配置应用按「文件 SHA-256 到位 → 经 Central 定向刷新目标 provider/cwd 目录与模型确认 → 逐项原生 reload 顶层会话」执行，只重载选定 provider，不重启 Pod 或破坏其他会话；部分失败如实报告，不自动重建。详见 [ADR 0030](../../docs/adr/0030-targeted-codex-catalog-reload.md)。
- 程序卷可重建，不属于持久数据或备份；持久卷与敏感凭据边界见[常驻环境数据保留边界](../../docs/operations/resident-and-paseo.md#常驻环境数据保留边界)。
