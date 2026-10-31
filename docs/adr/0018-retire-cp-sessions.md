# ADR 0018: CP 资源治理与独立 worker 唤醒

- **状态**：Accepted

## 设计

Paseo/原生客户端拥有常驻交互、thread/turn/session 和原生历史，CP 不维护会话表、事件流转发或重连对账。临时执行是独立领域，见 [ADR 0020](./0020-pi-ephemeral-execution.md)。

`POST /v1/containers/{id}/wake` 只受理资源准备：released 在已有环境锁内重读并 CAS 到 creating，返回 202；creating 为 202、running 为 200 幂等，failed/deleting 拒绝，忙返回冲突。running 表示资源就绪与运维 IPC 握手，不表示原生推理健康。

恢复要求持久化完整 refs，以已保存角色引用核验全部保留资源、归属和挂载，再对拍配置/副本与注册。缺原数据卷明确失败，不创建空卷；恢复失败不降级为首次供给。只有真正首次供给允许创建数据卷；可撤销 IPC token 与稳定身份分别处理。

运维 IPC 使用严格版本契约，保留受限 status/文件效果/原生运维调用，不提供 session/start 兼容入口或任意命令。stdio 只提供基础 IPC，不 spawn 原生 app-server。

## 理由与恢复边界

资源恢复只有一个 reconciler owner，短受理避免长 HTTP 等待成为另一套任务状态机。完整 refs 缺失或损坏需要人工核验，不能猜默认名字或创建新身份。

原始会话迁移不改写；Down 的空 schema 不恢复被删平台会话。原生历史、持久卷和配对不在平台会话表范围。版本配套与 DB 备份/回退步骤归 [运维手册](../operations/ops-runbook.md)。
