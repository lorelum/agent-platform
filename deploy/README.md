# 部署目录

| 目录 | 责任 |
| --- | --- |
| `self-hosted/` | 官方单路径自托管 Kustomize 套件与 mTLS 证书引导脚本（见[自托管部署指南](../docs/getting-started/self-hosting.md)） |
| `paseo/` | 适配版 `paseo-central` 源码固定、拉取与离线 mTLS 冒烟脚本（见 [`paseo/source.env`](paseo/source.env)） |
| `baseline/` | 业务 Secret 引导参照、原生默认配置参照与基础设施验证脚本 |
| `platform/` | CP/网关 Dockerfile、Secret 示例与镜像验收 |

集群自托管快速入口见 [`self-hosted/`](self-hosted/) 与[自托管部署指南](../docs/getting-started/self-hosting.md)；托管环境的静态期望态（Namespace、RBAC、Ingress/证书、CP、网关与 Paseo Central Deployment 等）由部署方通过外部 GitOps 仓库与 Flux（或独立集群清单）管理。动态 worker 资源由控制面管理，程序资产位于 `workers/` 与 `agents/`。本仓不提供生产静态面 apply/rollback 脚本。

部署、发布、数据恢复与回退见[基线操作说明](baseline/README.md)；日常运维见[运维手册](../docs/operations/ops-runbook.md)。
