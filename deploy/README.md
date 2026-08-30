# deploy —— 部署目录总览

本目录分两区，边界即演进关系：

| 区          | 定位                                                                | 生命周期                                           |
| ----------- | ------------------------------------------------------------------- | -------------------------------------------------- |
| `baseline/` | 已验证的手工部署基线：happy 中继 + codex worker 在 k3s 上的完整快照 | B 验证计划的对象；控制面接管 worker 供给后整体退役 |
| `platform/` | 平台自身的部署：control-plane 镜像与 manifests                      | 随控制面能力逐步生长                               |

- 基线操作手册见 [baseline/README.md](./baseline/README.md)
- **明文密钥绝不入库**：`baseline/manifests/secrets.yaml`、`baseline/users.txt` 已被 gitignore 拦截，提交的只有 `*.example` 模板
- 基线快照文件不做格式化（.prettierignore 拦截），必须与验证时的原始字节一致
