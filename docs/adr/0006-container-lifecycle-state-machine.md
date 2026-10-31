# ADR 0006: 常驻生命周期、释放与恢复

- **状态**：Accepted

## 设计

常驻环境由 `internal/environment/` 的单一 reconciler 和环境操作锁管理。状态及 HTTP 受理条件以 `contracts/http/control-plane.yaml` 与该领域实现为准；通道健康和装配结果不等于资源状态。

- release 先撤销通道、接受 released 期望，再缩到 0；顺序不得倒置，否则对拍可能按旧期望恢复副本。released 保留数据、稳定身份和运行组合，不执行自动 idle 回收。
- 副本期望从状态推导：released 为 0，运行/准备路径为 1。不增加另一份副本期望源。
- wake 为独立异步受理：released 接受后进入 creating，由已有 reconciler 恢复；不创建会话。细节见 [ADR 0018](./0018-retire-cp-sessions.md)。
- 完整资源引用代表恢复身份，恢复只复用可验证的原数据卷/身份，不以空卷或新身份替代。首次供给与保留资源恢复不能互相降级。
- purge 经显式确认及归属核查后清理资源并真删登记，deleting 是删除中或失败残留，不是永久墓碑，见 [ADR 0013](./0013-purge-delete-container-row.md)。

## 理由

期望先落库、效果随后收敛使请求中断仍可恢复，状态守卫和锁避免 release/wake/reconcile 相互覆盖。数据保留、算力释放和永久删除分别授权；不以自动活动探测推导删除或释放。
