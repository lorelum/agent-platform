# ADR 0020: Pi 临时执行的信任、授权与收集边界

- **状态**：Retired（仓库实现退役；不表示任何站点已排空）
- **关联**：[#576 §4.2](https://github.com/lorelum/agent-platform/issues/576)、[#594](https://github.com/lorelum/agent-platform/pull/594)

## 历史决策

旧临时执行使用独立任务 Pod，将不可信 Pi 任务、kubelet 的终止事实与受限可信收集器分开。CP 在受理时固定镜像、输入和预算；网关逐请求限制模型授权，重启不恢复额度。相比让常驻 Worker 或任务自身负责交付，这条路径隔离常驻数据和权限，也不信任任务自报结果；代价是特权收集器的残余风险，以及旧 CP 必须持续运行到完成收集和清理。

## 退役边界

站点升级前须按[运维手册](../operations/gateway-and-executions.md#从启用了旧-pi-服务的版本升级)完成排空、产物交付和备份。回退窗口内保留旧迁移与数据。
