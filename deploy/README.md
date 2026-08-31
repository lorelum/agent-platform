# deploy —— 部署目录总览

本目录分两区，边界即演进关系：

| 区          | 定位                                                                                      | 生命周期                                           |
| ----------- | ----------------------------------------------------------------------------------------- | -------------------------------------------------- |
| `baseline/` | 已固化基线：中继 + 双实例 worker 在 k3s 上的可复现部署（sops 密文 / 版本全 pin / 四脚本） | B 验证计划的对象；控制面接管 worker 供给后整体退役 |
| `platform/` | 平台自身的部署：control-plane 镜像与 manifests                                            | 随控制面能力逐步生长                               |

- 基线操作手册见 [baseline/README.md](./baseline/README.md)
- **明文密钥绝不入库**：`baseline/manifests/secrets.yaml`、`baseline/users.txt` 已被 gitignore 拦截；仓库持有的是 sops 密文（`secrets.enc.yaml`）与 `*.example` 模板
- 基线快照不做格式化（.prettierignore 拦截）
