# 部署目录

| 目录 | 责任 |
| --- | --- |
| `baseline/` | 业务 Secret 引导参照、原生默认配置参照与基础设施验证脚本 |
| `platform/` | CP/网关 Dockerfile、Secret 示例与镜像验收 |

平台静态期望态（Namespace、RBAC、Ingress/证书、CP、网关与 Paseo Central Deployment 等）由部署方通过外部 GitOps 仓库与 Flux（或独立集群清单）管理；动态 worker 资源由控制面管理，程序资产位于 `workers/` 与 `agents/`。本仓不提供静态面 apply/rollback 脚本。

部署、发布、数据恢复与回退见[基线操作说明](baseline/README.md)；日常运维见[运维手册](../docs/operations/ops-runbook.md)。
