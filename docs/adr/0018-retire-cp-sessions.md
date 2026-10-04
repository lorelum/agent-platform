# ADR 0018: 退役 CP 会话治理并保留独立 worker 唤醒

- **状态**：Accepted
- **日期**：2026-10-04
- **决策者**：项目维护者（#208 对齐及实施授权）
- **关联**：#208、#223；`openapi/openapi.yaml`、`ipc/ipc.schema.json`
- **取代**：部分 supersede ADR 0001 的 CP 会话 authoritative/流转发，ADR 0002 的 CP 会话访问职责（保留原生拓扑），ADR 0005 的 v1 会话契约/事件永久保留范围，ADR 0006 点 3 的 session-start wake；不改变 ADR 0013 的 purge 真删资源及 ADR 0017 的自动 idle 退役。

## 背景

CP 会话入口没有实际消费者。Paseo/原生客户端拥有真实交互和原生历史，CP 自有 SQLite sessions、TS Map、通知与重连对账没有消费闭环。旧入口仍附带 worker 唤醒，不能在退出会话职责时丢失资源能力。

## 考虑的选项

1. 继续维护 CP 会话治理并修复状态/订阅/恢复：需要无当前需求的长期状态机成本。
2. 删除治理，直接暴露同步 Wake：保留最长约八分钟 HTTP 等待、取消歧义及就绪前 running。
3. **删除治理，独立异步 wake 复用 creating/reconciler**：不增加任务表、waking 或长期双协议层；接受最多一个 reconcile 周期的启动延迟。

## 决策

选择 3。`POST /v1/containers/{id}/wake` 不开 thread/turn/session、不隐式登记；released CAS→creating 返回202，creating202/running200幂等，failed/deleting409 INVALID_STATE、missing404。幂等读不取长锁；released受理通过现有容器锁TryLock与锁内重读，忙返回409 CONFLICT，CAS成功才报受理。running只表示K8s就绪和运维IPC握手，不代表原生交互健康。

恢复身份复用持久化 `k8s_refs_json.complete=true`（首次供给全部对象完成或已纳管）。wake只受理完整refs；其后通过不创建保留对象的Resume核验全部资源/PVC、归属和挂载身份，再对拍配置/副本并等待注册。缺失原生数据卷明确失败，不创建空卷；恢复失败不降级complete/source，所以重启及重试不回到首次Provision。只有首次供给partial refs允许创建PVC；owned IPC Secret沿用release撤销、恢复重建语义。对象定位消费saved refs，不用展示name推导资源。

删HTTP会话入口、Go/TS登记/通知/对账与CP sessions表（新迁移10）；保留运维IPC、status、catalog reload所需认证/initialize/warmup/重连。stdio不spawn原生app-server，仅提供基础IPC。IPC严格升v2；v1/v2互相拒绝，v2不保留session/start兼容handler。事件只增不删仍约束同一兼容协议版本，不约束明确拒绝混用的新版本。

## 理由

恢复只有现有资源reconciler一个owner，持久化资源身份不会随请求或进程丢失。版本拒绝比静默误兼容可诊断；短受理与已有失败原因避免建立新治理体系。

## 代价 / 风险

- CP sessions删除不可逆；Down只恢复空schema。原生历史、PVC、配对与共享凭据不在迁移范围；历史审计保留。
- 无消费者入口在退役发布前的已知终态覆盖/订阅泄漏风险被接受，不另补临时会话治理。若重新发现真实消费者先迁移用途；#207原生故障仍需独立处置。
- v2升级采用运维窗口：先确保#209 evaluator已退出，停旧CP并一致性备份；操作者按DB refs直接更新动态Deployment，保持副本数/PVC/归属；released核验模板、唤醒后验hello。新CP worker镜像配置与模板一致。操作与配套旧镜像/DB回退见现有runbook。
- 完整refs缺失或损坏的旧登记拒绝wake，需人工核验恢复身份，不用猜测创建新数据卷。

## 何时重新评估

出现由CP承担无人值守执行、交付结果或跨进程执行恢复的真实消费闭环时重新立项；多框架镜像映射需求不自动恢复会话治理。

## 证据与关联

#208对齐结论与#223验收；ADR 0014的catalog进程重载保留，旧CP turn对账不再是它的依赖；ADR 0016发布SOP不变。历史ADR内容不改写。
