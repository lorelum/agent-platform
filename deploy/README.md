# deploy —— 部署目录总览

本目录分两区，边界即演进关系：

| 区          | 定位                                                                                                           | 生命周期                                           |
| ----------- | -------------------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| `baseline/` | 基础设施 + worker 镜像构建线：网关 / 隧道 / 密钥集群侧 bootstrap（版本全 pin）+ codex-worker 镜像（控制面供给的镜像源）；**worker 供给面已退役（#110）——manifest 生成/部署不再由本目录负责**；happy 已退役（#56） | 基础设施部分随平台演进（常驻化时网关等再议并入）；镜像构建线长期保留 |
| `platform/` | 平台自身的部署：control-plane 镜像与 manifests                                                                 | 随控制面能力逐步生长                               |

- 基线操作手册见 [baseline/README.md](./baseline/README.md)
- **密钥仅存集群 Secret**（密钥出库 #22）：真实密钥由 `baseline/scripts/bootstrap-secrets.sh` 在集群侧创建/轮换（live patch，零 PR）；仓库只持有 `*.example` 模板，任何明文/密文 Secret 不入库（`baseline/manifests/secrets.yaml`、`baseline/users.txt` 仍被 gitignore 拦截兜底）
- 基线快照不做格式化（.prettierignore 拦截）
