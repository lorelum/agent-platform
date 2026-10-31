# 部署目录

| 目录 | 责任 |
| --- | --- |
| `baseline/` | 业务 Secret 引导、默认配置参照和基础设施验证脚本 |
| `platform/` | CP/网关 Dockerfile、Secret 示例和镜像验收 |

静态期望态由 infra-gitops `apps/prod/agents/` 与 Flux 管理；worker 资源由控制面管理，程序资产位于 `workers/` 与 `agents/`。本仓不提供静态面 apply/rollback 脚本。

部署、发布、数据恢复和回退见[基线操作说明](baseline/README.md)；日常管理见[运维手册](../docs/operations/ops-runbook.md)。
