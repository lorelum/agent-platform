# ADR 0006: 容器生命周期状态机——released 停算力、deleting 墓碑与迁移白名单

- **状态**：Accepted（设计经 Issue #117 两轮拍板，实现随 #117 PR 合入）
- **日期**：2026-09-13
- **决策者**：维护者（Issue #117 任务卡裁定 → 缺口复核 → 两字段模型再收敛）
- **关联**：Issue #117（设计与验收）、ADR 0005（通道健康分层，本 ADR 复用其 Snapshot 五态）、`internal/lifecycle/lifecycle.go`、`internal/lifecycle/reconciler.go`、`internal/lifecycle/idle.go`、`openapi/openapi.yaml`
- **取代**：无（M2-a1 引入状态词汇时的隐式语义在此定型；无既有 ADR 被修改）

## 背景

### 问题

M2-e 之前容器生命周期只有事实语义没有状态机：

1. **Release = 删对象**：`DELETE /v1/containers/{id}` 删 Deployment/Service/ConfigMap（保 PVC）后置 released——「释放」与「删除」混在一个动作里，释放即丢失供给形态，无法廉价停算力；
2. **deleting 词汇存在无实写**：`validateContainerStatus` 接受 deleting，但没有任何路径产生它，真删除（含 PVC）缺失；
3. **状态写入散落直写**：`SetContainerStatus` 无条件写，#88 CAS 是唯一守卫；非法迁移（如 released→failed）无系统防线；
4. **idle 半成品**：`idle_policy_json` 列与读写 API 已有（M2-a），零评估器、零消费者；
5. **活动观测缺失**：自动释放需要「容器是否在干活」，但状态面没有可判定的活动数据模型。

### 约束与决策驱动

- 仓库已四起 drift 事故（#86/#94/#95-98/#111），replicas 期望态引入是第五个高危点——CAS 与 Scale 的顺序必须写死并有反例测试；
- `sessions.container_id` 是 NOT NULL FK 且 `foreign_keys=ON`——删除 containers 行必须连带处理历史会话；
- 单副本 + 3 RWO PVC（#94 F5）：restart 不可 surge，replicas 只在 0/1 之间切换；
- 老 DELETE 语义无存量调用方（grep 确认，前端未建），breaking 成本最低的时间窗口就是现在；
- 唤醒链必须复用 #88 轻路径自愈（Register 失败 → runtime_unavailable → 60s 重试），不造第二套恢复机制。

## 考虑的选项

### 选项 A：释放 = 删对象（维持现状），真删除另加端点

- 方案：保持 Release 删对象；新增 DELETE?purge 之类端点做含 PVC 删除。
- 优点：实现零变更。
- 缺点 / 风险：「停算力」与「删数据」仍耦合——临时省钱要冒重建供给链（image pull、PVC 重挂、adopt）的成本；唤醒无从谈起（对象已不存在，只能全重供给）。
- 迁移与回退：无。

### 选项 B：released = Scale 0 停算力保对象；deleting = confirm 真删除终态墓碑（选定）

- 方案：`POST /release` 幂等缩 0 保全部对象；`DELETE ?confirm=<id>` 二次确认真删除（对象 + PVC×3 + owned Secret）；deleting 为终态墓碑行（保留 DB 行，集群侧已不存在）。
- 优点：停算力是廉价可逆操作（唤醒 = Scale 1 + 重注册）；删除有明确二次确认与前置状态；PVC 生命周期与容器生命周期解耦点的语义清晰。
- 缺点 / 风险：DELETE 语义 breaking；deleting 行永久留存（存储成本一行）；Scale 0 后 pod 调度面与 IPC 通道断开（released 期间直连物理不可达——语义而非缺陷）。
- 迁移与回退：存量 released 容器（旧语义下对象已删）在新语义下 reconcile 会因对象缺失跳过（不打 failed），行为安全；回退 = revert PR。

### 选项 C：released + degraded 中间态（任务卡原案）

- 方案：增加 degraded 状态标记「快照拉不到但通道在」等中间情形。
- 缺点 / 风险：自动释放默认 off 的阶段没有消费者，是死代码；其判定素材可由阻塞审计积累，M4 需要时再升格（零迁移）。
- 迁移与回退：不采纳，非目标留痕。

## 决策

1. **状态机白名单**：`creating→{running,failed}`、`running→{released,failed}`、`failed→{creating,released}`、`released→{running,deleting}`；deleting 无出边（终态）。守卫落 lifecycle 层：**无条件写（SetContainerStatus 系）经 `setStatusGuarded` 强制走白名单**（from 取锁内确认的快照状态，非法迁移 typed error 不入库），CAS 类操作由 SQL WHERE 语义承载同款守卫；自环 = 幂等重写放行（wake 路径 CAS 先置 running、重供给完成后再写一次）。不新增 pending/created 词汇。
2. **released = 停算力保对象**：`Unregister → ConditionalRelease CAS（先）→ Scale 0（后）`——顺序硬约束，颠倒时 reconcile 窗口会用旧期望（replicas=1）把 0 副本修回。CAS 后链断由 reconcile 按 released⇒0 自愈（对象缺失只跳过不打 failed）。
3. **replicas 期望由状态推导**：`workerSpec()` 按状态注入 `Replicas *int32`（released⇒&0，其余⇒&1，nil=模板默认 1）——provision/唤醒/激活/reconcile 四路自动继承，不加列。
4. **deleting = 墓碑终态**：confirm 真删除（`DeleteWithPVCs`：三对象 + PVC×3 + owned Secret，两阶段归属校验）后置 deleting 并**保留行**——FK 约束禁止删行，历史 sessions 与审计完整；「集群侧已不存在」由状态语义表达。
5. **唤醒 = 状态推导的加速路径**：session start 打到 released → `ConditionalWake CAS（先）→ provisionLocked 重路径`（幂等 create-or-update 即 Scale 1，内含 WaitReady/Register，失败走 fail(runtime_unavailable) → #88 轻路径自愈）。唤醒开新会话；thread/resume 历史接续非目标（#114）。
6. **活动快照两字段**：`ActivitySnapshot{Turns *int（nil=unknown）, ChannelState}`——机制不存在的维度（SSE/Action）不进数据模型；快照进详情 API 不入库。
7. **idle 评估默认 off**：`idle_policy_json` NULL = 不评估（与展示默认 30min 严格区分）；阻塞（Turns unknown / 通道非 healthy / 源失败）= fail-closed 审计 `{field, tick}` 后重置计时；连续 N 分钟全闲 → Release；计时在内存（重启重置 = 保守方向）。

## 后果

- DELETE 语义 breaking：`/release` 拆分出去，旧调用方（无）不受影响；openapi 同步 + 双生成物。
- 顺序反例测试两处（CAS→Scale 0 / CAS→Provision）成为仓库第五起 drift 的永久防线。
- released 容器参与 reconcile 副本对拍（released⇒0），但对象缺失/不可变漂移跳过不打 failed——对象删除的正规路径只有 purge。
- deleting 行永久留存；如未来需要物理清行，需先解决 sessions FK（新决策，另行 ADR）。
- M4 接 SSE/Action 时 ActivitySnapshot 扩字段零迁移；degraded 升格有阻塞审计素材。

## 验证

顺序反例 ×2、白名单表驱动、purge confirm/归属/幂等、wake 失败自愈、idle 七场景（NULL off / 回收 / unknown 阻塞 / 通道阻塞 / 源失败 / 豁免 / 窗口重置）、replicas 漂移修回（k8s 层 + lifecycle 层）均有测试；live 验证单见 #117（释放→直连不可达→session start 唤醒→新会话 completed→repaired 对拍→idle 全闲回收）。
