# ADR 0016: 静态 GitOps 与动态资源所有权

- **状态**：Accepted

## 设计

- infra-gitops `apps/prod/agents/` 持有 CP、网关、router、入口、TLS、策略及静态数据卷声明，Flux 收敛静态字段；本仓库不维护第二份可部署清单或 apply.sh 部署路径。
- worker 的 Deployment、Service、角色数据卷、ConfigMap 和 owned Secret 由 CP 按 SQLite 期望态管理，Flux 不登记或 prune。共享装配 Secret 归对应领域，不误归 worker。
- Namespace 与 CP 数据 PVC 使用 `kustomize.toolkit.fluxcd.io/prune: Disabled` 防误移出清单导致级联/数据删除；这不防人工 delete。SQLite PVC 是期望态真源，备份与人工删除仍须严格治理。
- CP manifest 不声明 replicas，让维护中的 scale 0/1 不被 SSA 顶回。静态 env 全量由 Git 管理，紧急手改需先 suspend Flux；resume 会恢复 Git 值，不能把手改当持久配置。
- apiserver 出向按实际 DNAT/hostNetwork 路径配置，节点 IP literal 及相关探针规则由部署库维护。选择器不自动匹配 hostNetwork 流量，节点变更需核对这些规则。

## 发布与恢复

本仓库先合入代码、main CI 成功并发布不可复用 tag；CP/网关通过 infra-gitops 镜像 bump 后由 Flux rollout，不在发布 PR 预引未存在镜像。

常驻程序采用完整候选和实例固定组合，只有显式整组更新改变旧实例，不用 per-framework env 驱动常驻自动升级，见 [ADR 0029](./0029-multi-agent-resident-environment.md)。`framework_images` 中临时 Pi runtime 的 digest 准入仍属执行领域。

恢复需静态面、匹配 DB、数据卷与 Secret 分别可用；Flux 拉回清单不代表数据已恢复。回退不能只 revert 源码而忽略 DB 格式、身份和已接受组合。密钥值始终在集群侧，不进入 Git。

## 理由与风险

GitOps 管稳定部署、CP 管分钟级动态事实，避免双控制器相互修复。代价是跨库发布时序和 SSA 字段所有权；网络效果与恢复结果必须现场核验，不能由 YAML 或历史实验推断。运维步骤见 [运维手册](../operations/ops-runbook.md)。
