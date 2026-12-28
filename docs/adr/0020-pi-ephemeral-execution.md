# ADR 0020: Pi 临时执行的信任、授权与收集边界

- **状态**：Retired（仓库实现退役；不表示任何站点已排空）
- **关联**：[#576 §4.2](https://github.com/lorelum/agent-platform/issues/576)、[#594](https://github.com/lorelum/agent-platform/pull/594)

## 历史决策

旧临时执行使用独立任务 Pod，将不可信 Pi 任务、kubelet 的终止事实与受限可信收集器分开。CP 在受理时固定镜像、输入和预算；网关逐请求限制模型授权，重启不恢复额度。相比让常驻 Worker 或任务自身负责交付，这条路径隔离常驻数据和权限，也不信任任务自报结果；代价是特权收集器的残余风险，以及旧 CP 必须持续运行到完成收集和清理。

## 退役边界

[AP Sandbox 的设计](./0038-ephemeral-sandbox-domain.md)使用独立会话式现场与在线交付，不兼容旧 Pi API，也不接管其数据或清理。共享[网关临时授权](./0021-gateway-protocol-groups-execution-auth.md)继续使用。升级前由部署方在旧版本[停受理、排空、处理产物并准备回退](../operations/gateway-and-executions.md#从启用了旧-pi-服务的版本升级)。旧迁移与数据保留在回退窗口内；不以代码退役代替站点验收。
