# deploy —— 部署目录总览

本目录分两区，边界即演进关系：

| 区          | 定位                                                                                                           | 生命周期                                           |
| ----------- | -------------------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| `baseline/` | 密钥集群侧 bootstrap（bootstrap-secrets.sh）+ 基线配置参照及验证脚本（worker 镜像资产位于 `agents/`）；**静态面（含网关线）已全部移库 infra-gitops `apps/prod/agents/`（ADR 0016，infra-gitops PR #9/#10），apply.sh 已退役**；worker 供给面已退役（#110）；happy 已退役（#56） | 密钥与基线操作参照长期保留 |
| `platform/` | 平台自身镜像构建线：control-plane / llm-gateway-v2 Dockerfile 与 Secret 模板（**manifests 已移库 infra-gitops，ADR 0016**）                                                                 | 随控制面能力逐步生长                               |

- 基线操作手册见 [baseline/README.md](./baseline/README.md)
- **密钥仅存集群 Secret**（密钥出库 #22）：真实密钥由 `baseline/scripts/bootstrap-secrets.sh` 在集群侧创建/轮换（live patch，零 PR）；仓库只持有 `*.example` 模板，任何明文/密文 Secret 不入库（`baseline/manifests/secrets.yaml` 仍被 gitignore 拦截兜底）
- 基线快照不做格式化（.prettierignore 拦截）

- Agent 镜像与运行代码按框架归属：[`agents/codex/resident/`](../agents/codex/resident/README.md)、[`agents/pi/execution/`](../agents/pi/execution/README.md)；平台镜像构建上下文仍为仓库根。
