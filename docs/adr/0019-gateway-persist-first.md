# ADR 0019: 网关管理写采用 persist-first 确认

- **状态**：Accepted

## 决策

### 成功、失败与预算

- 写 **200** 表示合法目标状态已确认存在于 Secret，且处理请求的实例已发布或此前已发布。响应配置、`generation` 与确认源 RV 绑定本次结果，不拼接后续并发结果；同内存值也必须确认持久化源。
- 这是可被后续写覆盖的状态确认，不是不可覆盖的操作回执；不承诺全副本发布、上游可用或未来请求永远使用该版本。
- 明确拒绝不发布拟写状态。提交结果未知时只做**一次有界 GET** 核验，不后台补写、不重试写；其他值不能证明本次未写入。合法目标被确认且本实例发布可成功，否则保留未知，不能声称必然未写。持久化已确认但发布失败也不报成功。
- 排队请求以 `queued → started` / `queued → canceled` CAS 竞争：取消先赢属于未开始超时，不得迟到执行；开始先赢后的提交结果无法确认则属于未知，不能以调用超时推断未写。
- CP client 的 **20s** 总预算包含 GET preflight 与写请求；Gateway **15s** 总预算包含 alias GET、排队、持久化与确认；单次源操作默认 **10s**，受剩余总预算约束。
- 不记录所有操作、不引入账本；LKG、watch/relist 恢复、安全脱敏及组 RV 并发约束不变。

### 发布与观察

串行发布路径停止旧观察 producer（含在途 relist GET），等待退出并弃用旧 channel；确认合法目标后直接发布（或确认已发布），再从确认 RV 启动使用**新 channel** 的观察流。迟到事件即便落入旧 channel 也不能被新观察代消费。观察流换代与配置 generation 是不同概念；RV 不透明，不作数值排序。未知/失败路径仍恢复观察，不后台补写。

`persistence` 的 `synced` / `failed` 表示源健康；其 `resourceVersion` 是**观察游标**，包括 bookmark 推进。组-only event 可推进游标而不更换活跃配置。确认字段：

```text
confirmation?: { semantics: 'persist-first', resourceVersion: string }
```

confirmation RV 是本次写结果或 GET 当前快照的**发布确认源版本**，不必等于后来推进的观察游标。同值确认可更新确认源版本，但不改变 `generation` / `LoadedAt`。Gateway 配置 GET 与成功写均返回 confirmation；写响应不得缺省确认。

CP 直接发送写请求，核验 200、confirmation 与配置/generation 的结果绑定，缺失或非法不报成功。不做旧网关能力探测或 memory-first fallback。契约真源为 `contracts/http/control-plane.yaml` 与 `contracts/http/gateway.yaml`。

## 理由

persist-first 让成功与可恢复状态对齐；直接发布不依赖 watch 到达时机。channel 换代以生产者生命周期和消费通道隔离迟到结果，不需要比较 RV 大小。

## 代价 / 风险

同步源调用增加延迟和失败面；未知状态需要操作者核验，后续覆盖仍合法。观察流重建增加取消/恢复协调成本，多副本收敛不等于全副本确认。


升级/回退须冻结相关写入，保持 CP/网关配套并核对持久源，不以源码回退代替配置恢复。操作见 [运维手册](../operations/ops-runbook.md)。
