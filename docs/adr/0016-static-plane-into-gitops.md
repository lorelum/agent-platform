# ADR 0016: 静态 GitOps 与动态资源所有权

- **状态**：Accepted

## 背景与约束

平台静态服务和按请求创建的 worker 具有不同变化频率与所有者。若 CP 与 Flux 同时管理同一对象字段，维护时 scale/env 修改可能被顶回，删除清单也可能触发动态资源或数据卷被 prune。

发布代码、发布镜像和部署镜像是三个动作。部署引用必须在镜像确实可拉取之后更新，数据库与实例接受的组合不能被部署库中的浮动标签覆盖。

## 设计

- 部署方的外部 GitOps 仓库（如 Flux 管理的静态清单）持有 CP、网关、`paseo-central`、入口、TLS、网络策略及静态数据卷声明，由 GitOps 控制器收敛静态字段；本仓库不维护第二份生产可部署清单或 `apply.sh` 部署路径。
- worker 的 Deployment、Service、角色数据卷、ConfigMap 和 owned Secret 由 CP 按 SQLite 期望态管理，Flux 不登记或 prune。共享装配 Secret 归对应领域，不误归 worker。
- Namespace 与 CP 数据 PVC 使用 `kustomize.toolkit.fluxcd.io/prune: Disabled` 防误移出清单导致级联/数据删除；这不防人工 delete。SQLite PVC 是期望态真源，备份与人工删除仍须严格治理。
- CP manifest 不声明 replicas，让维护中的 scale 0/1 不被 SSA 顶回。静态 env 全量由 Git 管理，紧急手改需先 suspend Flux；resume 会恢复 Git 值，不能把手改当持久配置。
- apiserver 出向按实际 DNAT/hostNetwork 路径配置，节点 IP literal 及相关探针规则由部署库维护。选择器不自动匹配 hostNetwork 流量，节点变更需核对这些规则。

## 替代方案与取舍

- **本仓 apply 脚本管理全部资源**：路径集中，但没有静态 GitOps 的漂移治理，还与 CP 动态供给重叠。
- **Flux 登记全部 worker**：声明统一，却要求每次生命周期操作改 Git，并产生双控制器争用。
- **静态面归外部 GitOps 仓库，动态面归 CP**：采用。通过对象与字段所有权划分，接受跨库镜像发布/部署时序和显式维护流程。

## 发布与恢复

本仓库先合入代码、main CI 成功并发布不可复用 tag；CP/网关通过外部 GitOps 仓库镜像 bump 后由 Flux rollout，不在发布 PR 预引未存在镜像。

常驻程序采用完整候选和实例固定组合，只有显式整组更新改变旧实例，不用 per-framework env 驱动常驻自动升级，见 [ADR 0029](./0029-multi-agent-resident-environment.md)。`framework_images` 中临时 Pi runtime 的 digest 准入仍属执行领域。

恢复需静态面、匹配 DB、数据卷与 Secret 分别可用；Flux 拉回清单不代表数据已恢复。回退不能只 revert 源码而忽略 DB 格式、身份和已接受组合。密钥值始终在集群侧，不进入 Git。

## 理由与风险

GitOps 管稳定部署、CP 管分钟级动态事实，避免双控制器相互修复。代价是跨库发布时序和 SSA 字段所有权；网络效果与恢复结果必须现场核验，不能由 YAML 或历史实验推断。运维步骤见 [运维手册](../operations/ops-runbook.md)。

## 运营后果

prune Disabled 保护清单调整，不保护人工删除；Flux 收敛只恢复声明，不恢复数据或凭据。维护须先明确需要暂停的控制器及字段，恢复调谐后核对 Git 值，不能将紧急手改当作长期配置。

只有出现新的实际资源所有者或独立运行边界时才调整分工，不能因目录重排复制一套可部署 manifest。
