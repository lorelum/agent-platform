# ADR 0017: 退役自动 idle 回收

- **状态**：Accepted
- **日期**：2026-10-03
- **关联**：Issue #209
- **取代**：部分 supersedes ADR 0006 决策点 6（活动快照）与 7（idle 评估）；其它生命周期决策不变。

## 背景

`agent/status` 只统计 CP 登记的 sessions Map，不能覆盖 Paseo 自有进程的活动（ADR 0002）。健康通道与局部 turns=0 不能证明整个 worker 空闲。当前没有建设完整活动探测或无人值守执行治理的需求。

## 考虑的选项

- **退役自动回收（采用）**：删除评估器、策略和专属计数，减少误停算力风险；接受人工释放资源与旧客户端 breaking change。
- **建设覆盖原生交互的活动信号**：可保留自动释放，但需解决多进程覆盖、unknown、失联与可靠性模型，超出当前需求，不以新框架替代退役。

## 决策

删除 evaluator/timer/后台装配、idle-policy GET/POST、详情 activitySnapshot、策略 UI/storage 方法；迁移 9 删除 `idle_policy_json`。旧路由直接 404，不设永久兼容层或新自动释放机制。历史 idle 审计保留，不续造 blocked 日志。

`agent/status` 保留 appServer 三态与已认证 connections；删除 activeTurnCount 及 sessions 依赖，不把缺失解释为 0。本单不提升 protocolVersion：响应仍为泛型对象，不删 method/事件。旧 CP 的可空解码是偏差容错，不是推荐升级顺序或全客户端无损兼容承诺。

保留手动 Release/Wake、CAS/状态守卫、session/start 现有唤醒、released⇒0 reconcile、runtime 通道诊断与 catalog reload。`hasActiveTurn()` 仍供会话断连对账使用。独立 wake 与会话退役归 #208，不触碰 PVC、原生历史或凭据。

## 理由

删除无法证明 whole-worker 空闲的自动决策比延续局部计数或保留休眠开关更可靠；现有 runtime 诊断独立满足通道排障，无需活动快照。

## 代价 / 风险

- 不再按空闲自动释放，需人工 release。旧策略客户端须更新，控制台升级后强制刷新。
- DROP COLUMN 不可恢复策略值；Down 只恢复全 NULL 的 nullable TEXT 列，不是完整回退。
- **先停旧 CP 并作一致性 SQLite 备份，再部署无 evaluator 的 CP/控制台，最后更新 worker 去计数**。排除其它旧写者；遵守 WAL/backup 纪律，不能只复制活跃主文件。仅改 worker tag 不代表存量 pod 已更新；发布仍走 ADR 0016，不预 bump tag。
- 旧镜像不可直接配新 schema。回退需停新 CP、恢复对应升级前 DB 并核对升级后元数据差异；**启动旧 CP 前显式禁用旧 idle 策略**，否则备份中的启用配置会恢复自动回收。回填列方案须另外验证旧版本兼容性。

## 何时重新评估

出现明确的无人值守资源治理需求，且有经验证覆盖 Paseo/原生进程的活动信号、unknown 语义及发布/回退安全方案时，另行决策是否恢复自动回收。
