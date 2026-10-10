# deploy —— 部署目录总览

本目录分三区，边界即演进关系：

| 区          | 定位                                                                                                           | 生命周期                                           |
| ----------- | -------------------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| `baseline/` | 密钥集群侧 bootstrap（bootstrap-secrets.sh）+ worker 镜像构建线（codex-worker 镜像，控制面供给的镜像源）；**静态面（含网关线）已全部移库 infra-gitops `apps/prod/agents/`（ADR 0016，infra-gitops PR #9/#10），apply.sh 已退役**；worker 供给面已退役（#110）；happy 已退役（#56） | 镜像构建线与密钥脚本长期保留 |
| `platform/` | 平台自身镜像构建线：control-plane Dockerfile 与 Secret 模板（**manifests 已移库 infra-gitops，ADR 0016**）                                                                 | 随控制面能力逐步生长                               |
| `runtime/`  | Pi 运行时镜像构建线（ADR 0020 决策 3，#242）：Node 24 + Pi 1.1.0 + wrapper，init 容器复制进执行 Pod；详见 [runtime/README.md](./runtime/README.md) | 随 Pi 版本升级发布新镜像 |

- 基线操作手册见 [baseline/README.md](./baseline/README.md)
- **密钥仅存集群 Secret**（密钥出库 #22）：真实密钥由 `baseline/scripts/bootstrap-secrets.sh` 在集群侧创建/轮换（live patch，零 PR）；仓库只持有 `*.example` 模板，任何明文/密文 Secret 不入库（`baseline/manifests/secrets.yaml` 仍被 gitignore 拦截兜底）
- 基线快照不做格式化（.prettierignore 拦截）
