# Resident base 与 Codex / OMP 资产

常驻环境由公共基座和各 agent 的固定资产独立交付，不再构建或发布旧一体 `codex-worker`；默认新组合同时提供 Codex 与 OMP：

| 所有者 | 输入 | 镜像 / 职责 |
| --- | --- | --- |
| 公共层 | `workers/resident/Dockerfile`、`paseo-patch.lock`、`resident-start`、`supervisord.conf` | `resident-worker`：系统工具、Paseo、supervisor、公共 TS 运维 runtime |
| Codex | 本目录 `Dockerfile`、`export-agent-assets`、`worker-package*.json` | `codex-assets`：固定 Codex 0.169.0 程序与专属依赖 |
| OMP | `agents/omp/resident/Dockerfile`、`export-agent-assets`、`package*.json` | `omp-assets`：OMP 19.1.1、固定 Bun 1.4.4 与专属依赖 |
| 公共 TS 包 | `workers/ops-runtime/` | IPC 认证/诊断、公共 Paseo 定向 reload、Codex catalog 与 OMP 配置应用；不拥有会话治理 |

三个 Dockerfile 的构建上下文均为**仓库根**。公共层从经 SHA-256 校验的公开补丁构建固定 Paseo 0.17.4，公共 TS 运维 runtime 锁定同版 Paseo client。各 agent 的依赖与锁位于各自资产目录。更新 npm 依赖时在对应包目录重新生成锁文件。镜像通过 `npm ci` 安装依赖，worker 启动时直接使用镜像内的程序。

## 构建与真实组合冒烟

仓库根执行（不推送）：

```sh
patch_dir=$(mktemp -d)
trap 'rm -rf -- "$patch_dir"' EXIT
bash workers/resident/fetch-paseo-patches.sh "$patch_dir/context"
docker build --build-context paseo-patches="$patch_dir/context" -f workers/resident/Dockerfile -t agent-platform/resident-worker:ci .
docker build -f agents/codex/resident/Dockerfile -t agent-platform/codex-assets:ci .
docker build -f agents/omp/resident/Dockerfile -t agent-platform/omp-assets:ci .
python3 workers/resident/test/image-smoke.py agent-platform/resident-worker:ci agent-platform/codex-assets:ci agent-platform/omp-assets:ci
```

`/opt/agent-assets/codex` 是完整 npm prefix，含 `node_modules` 及其相对 `.bin` 链接。资产入口 `/usr/local/bin/export-agent-assets TARGET_DIRECTORY` 只导出该目录内容，不拼接 rootfs。普通 Kubernetes init 将 emptyDir 挂到 `/opt/agents/codex` 并传入该路径；全部 init 成功后主容器挂同一程序目录。公共 PATH 包含 `/opt/agents/codex/node_modules/.bin`，外部 `codex` 命令、`/root/.codex` 配置/历史和 `/opt/agent-runtime` 路径不变。不在启动时联网装包。

组合冒烟实际运行两个资产 init，把程序导出到临时 Docker volume，再由公共基座启动原生 Paseo/Codex/OMP 和运维 runtime。覆盖认证、真实模型请求、双 provider 定向刷新与上下文保留、分页、多 cwd、部分失败、归档/child/background/其他 provider/其他 daemon 排除及共享进程稳定性；再换独立容器，从同一普通状态卷继续真实 OMP CLI 会话、数据库、附件与 memory。只读程序卷模拟 init 失败，失败后不创建主容器。脚本始终清理自己的临时容器和卷。

初始 OMP 会话按依赖分组并发启动（最多三个），日志记录阶段耗时；201 个真实分页会话、原生 ready 与 240s 总期限、全部行为断言保持不变。

`workers/resident/test/smoke-worker.py` 同时执行 `/usr/local/bin/resident-start`，覆盖新目录、已有配置、有效/悬空用户链接和旧平台 Codex 链接；只迁移指向 `/etc/codex-config/config.toml` 的旧平台链接。Paseo 配置不覆盖已有文件/链接，身份文件不修改。真实启动仍由 supervisor 先校验 Secret-backed 身份，再启动 Paseo；不会生成替代身份。

Paseo 冷启动会后台下载、解压本地语音模型。`lbzip2` 默认按宿主机 CPU 数启动解压 worker，不遵循容器 CPU quota；并行解压可挤占首次 OMP RPC 启动，使其超过原生 20s ready 期限，并被 Paseo 缓存为失败。公共镜像设置 `LBZIP2=-n1`，将每个后台解压进程限制为一个 worker；语音功能、ready 期限和显式 provider 刷新语义不变，不增加自动重试。组合冒烟用真实多块 `.tar.bz2` 解压验证并发上限（含协调线程最多四个）与输出完整性。

OMP 资产导出到 `/opt/agents/omp`，PATH 提供其 `bin/omp` 与 `bin/bun`。原生 `config.yml` / `models.yml` 链接到单个只读 `/etc/omp-config` 投影，普通状态仅链接到 `/var/lib/omp-state`，不整体持久化 `.omp`。只有已交付 OMP 且原配置未显式设置 `agents.providers.omp` 时，启动才补充 `enabled:true`。显式禁用不被覆盖，需修改的用户配置链接失败关闭。

MCP 可用性由固定组合的 `mcpVersion: "1"` 声明，不为旧组合隐式添加挂载。接受输入只存在实例 Secret，公共 `mcp-config` 启动器校验投影摘要后生成 memory emptyDir 原生文件。Codex 普通卷只留不含平台 MCP 的基础设置。OMP 19.1.1 的平台 literal 适配随专属资产交付，CLI 与 SDK 使用同一 shipped source 实现。恢复及验证边界见[运维手册](../../../docs/operations/ops-runbook.md#mcp-来源与显式应用351)。组合文件回归不代表真实 MCP 工具调用验收。

用户级指令不属于共享 skills：Codex 原生 `/root/.codex/AGENTS.md` 留在原卷；OMP 原生 `/root/.omp/agent/AGENTS.md` 仅链接到 `/var/lib/omp-state/instructions/AGENTS.md`。启动只建链接，不重放平台内容。显式覆盖/清除、首次回执及原生优先级见[运维手册](../../../docs/operations/ops-runbook.md#命名用户指令与显式应用336)。

指令专属冒烟（不推送）：

```sh
python3 workers/resident/test/instructions-smoke.py agent-platform/resident-worker:ci agent-platform/codex-assets:ci agent-platform/omp-assets:ci
```

实际 HTTP handler → 认证 TCP IPC → 本地 Paseo/锁版原生程序，检查两种 agent 的用户指令和项目指令进入原生模型请求，覆盖 Reload 后/新会话、零 turn 失败、定向排除、历史/模型与 daemon 保留、Codex override 遮蔽及替换容器复用原卷。模型是 loopback 协议 fixture，不是实际 LLM 或生产集群验收；脚本清理自己的临时容器、卷、组合镜像和测试二进制。


## CI 与完整候选交付

- PR：公共基座、ops-runtime、Codex/OMP 资产或 resident 冒烟输入发生变化时，运行完整组合冒烟。镜像输入未变化的组件优先复用 PR 基线提交已验证的镜像 digest。仅修改冒烟脚本和夹具时也可复用三张镜像。Pi execution 独立验证。
- main：各镜像按自己的输入独立构建，未变化者复用直接前驱的不可变 sha tag；全部发布完成后拉取本提交的基座/资产，运行组合冒烟。`main`/sha tag 本身不是可用候选。
- baseline tag：复用已完成的 main 产物，完整 retag 清单为 `control-plane resident-worker codex-assets omp-assets llm-gateway-v2 pi-runtime`。任一 retag/pull/组合冒烟失败，不生成/上传候选，不改变上一登记。
- 组合冒烟、执行器身份和 mTLS 检查通过后，CI 交付 `resident-candidate-<baseline-tag>` artifact。`resident-candidate.json` 为默认 standalone 候选，`resident-candidate-central-v1.json` 供中央接入部署完成后显式登记。同一 run 日志记录实际 pull digest 和组合运行证据。

每个候选文件包含一个完整对象。以默认 `resident-candidate.json` 的镜像字段为例：

```json
{
  "base": {"repository": "ghcr.io/lorelum/agent-platform/resident-worker", "tag": "baseline-vX.Y"},
  "agents": {
    "codex": {"repository": "ghcr.io/lorelum/agent-platform/codex-assets", "tag": "baseline-vX.Y"},
    "omp": {"repository": "ghcr.io/lorelum/agent-platform/omp-assets", "tag": "baseline-vX.Y"}
  }
}
```

管理员下载与目标接入模式匹配的 CI 产物，核对来源后原样登记。中央候选包含 `paseoLinkVersion: central-v1`。Control Plane 校验固定镜像仓库、相同 tag 和完整组合。`image-smoke.py --candidate PATH` 只在组合冒烟成功后写入两个文件，发布登记使用成功 tag run 的产物。

候选登记不滚动旧实例；创建/显式整组更新的固定引用、running/released/Deployment 缺失旧记录事实核对、维护切换、原数据和身份恢复均归 #304。旧一体镜像不可能凭改记录转换为等价拆分资产；切换必须显式确认中断和程序变化。备份与迁移流程见 [运维手册](../../../docs/operations/ops-runbook.md)，架构边界见 [ADR 0029](../../../docs/adr/0029-multi-agent-resident-environment.md)。

## Catalog 与身份边界

显式配置应用是文件 SHA-256 到位 → 本地目标 provider/cwd 目录刷新与模型确认 → 逐项原生 reload 顶层会话。Codex 与 OMP 共用 `workers/ops-runtime/src/paseo/reload.ts`，只重载选定 provider，不重启共享 Paseo、IPC 或 Pod；部分失败按文件/目录/会话显示，不自动重建或续跑。见 [ADR 0030](../../../docs/adr/0030-targeted-codex-catalog-reload.md)。

公共 supervisor 通过 `resident-paseo` 启动原生 PID-lock supervisor，按已受理组合选择 standalone 或中央执行器。保持 `--no-relay --no-inject-mcp --no-web-ui`。正常 SIGTERM 仅发给 PID-lock owner，20s 后以进程组兜底；不删 PID lock、不按端口杀进程。

普通数据保留边界见[常驻数据保留说明](../../../docs/acceptance/resident-data-retention.md)。程序卷可重建，不属于持久数据或备份；不提供运行中独立安装/卸载 agent。身份私钥仍以每实例 immutable Secret 为真源，普通初始化和程序交付均不写身份。
