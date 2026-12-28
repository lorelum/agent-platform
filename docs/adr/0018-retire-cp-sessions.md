# ADR 0018: CP 资源治理与独立 worker 唤醒

- **状态**：Accepted

## 背景与约束

Paseo/原生客户端已经拥有真实交互与历史；CP 再维护 session/turn 和事件重连，会形成第二份可能陈旧的会话解释。资源恢复因此应与创建会话分离，唤醒 worker 不能隐含启动或续接用户任务。

恢复必须证明原数据与身份仍在。只看环境名称或缺少部分引用就走首次供给，会把空环境伪装成原环境，造成静默数据与配对丢失。

## 设计

Paseo/原生客户端拥有常驻交互、thread/turn/session 和原生历史。CP 不维护原生会话表、事件流转发或重连对账。临时 Sandbox 是独立领域，见 [ADR 0038](./0038-ephemeral-sandbox-domain.md)。

`POST /v1/containers/{id}/wake` 只受理资源准备：released 在已有环境锁内重读并 CAS 到 creating，返回 202；creating 为 202、running 为 200 幂等，failed/deleting 拒绝，忙返回冲突。running 表示资源就绪与运维 IPC 握手，不表示原生推理健康。

恢复要求持久化完整 refs，以已保存角色引用核验全部保留资源、归属和挂载，再对拍配置/副本与注册。缺原数据卷明确失败，不创建空卷；恢复失败不降级为首次供给。只有真正首次供给允许创建数据卷；可撤销 IPC token 与稳定身份分别处理。

运维 IPC 使用严格版本契约，保留受限 status/文件效果/原生运维调用，不提供 session/start 兼容入口或任意命令。CP 不拥有本地 stdio 执行端，stdio 入口仅保留用于 TS runtime 本地测试夹具。

### AP 自定义 OMP Run

AP 自定义 OMP 任务由 CP 受理。SQLite 保存账号私有的定义版本、对话和 Run、请求键、真实绑定版本和可重放的事件。CP 先持久化受理记录，再通知消费者。API 与交互入口共用派发。Central 在已授权的 Worker Host 内保存展示位置和会话句柄，通过私有 mTLS admission 入口读取 AP 会话和控制指定 Run。Worker 状态流通知新对话，订阅者用列表和游标恢复。见 [#475](https://github.com/lorelum/agent-platform/issues/475)、[#477](https://github.com/lorelum/agent-platform/issues/477) 和 [Central ↔ AP 合同](../../contracts/agent-run/v1/paseo.md)。

Run 复用 Worker bridge 的私网 4601 和 Pod 服务端 TLS。CP 用已有 Worker 签发根在内存签发短期 `run-control-plane` 客户端叶子，Worker 从服务端证书链加载公开根，并分别验证 Run 与 Central 的根、URI 和 `clientAuth`。Run 身份只进 Run 路由，Central 原生和终端身份沿用原入口。CP 同时核对 Service DNS、Pod UID 和签发记录中的叶子。这样可复用私网路由及 CP 现有的 Secret 权限，又保留两个入口各自的授权。见 [Worker Run 合同](../../contracts/agent-run/v1/protocol.md)。

Worker bridge 监管 SDK 进程，连接的生命周期不影响执行。每个对话在 OMP 专用状态卷上拥有隔离的工作目录和 SDK 历史，每轮拥有独立的 Run claim。同一对话只有一个活动 Run。派发前 CP 持久化目标 Pod 和实际使用的授权 revision。续轮只有在 Worker 能打开相容的已保存 SDK 历史时才启动，仍按当前授权绑定定义。

SDK 提供活动输出及实际输入队列。OMP SDK 19.1.1 的 `joinActiveTurn` 依赖上层 `AgentSession.prompt`，且会展开文件引用，AP 因而在同一同步步骤核验活动状态并调用 SDK 的 `agent.steer`。Worker 确认接收后保存操作回执。输入仍按纯文本处理，停派确认依赖 SDK 观察到中断。当前定义仅支持零工具，权限响应要求实际存在的待审批调用。

断线后 CP 按原 Pod 和 Run ID 回读，直到持久观察证明终态。中途失去原来的运行实例或证据不足时保存 `unknown`。SDK 历史只能用于用户明确创建的下一轮，原 Run 不重放。配套升级 CP、Worker bridge 和 OMP SDK 资产。迁移保留原 #475 的 C/R、输入、已保存报告及绑定状态。回退须恢复升级前数据库备份。

## 替代方案与取舍

- **CP 继续代理并登记会话**：可统一自有接口，但需要持续同步原生状态，并承担重连、历史与版本治理。
- **由客户端建会话顺带唤醒**：入口少，却将资源可用性绑定到特定交互客户端，失败语义混合。
- **原生拥有交互，CP 提供独立 wake**：采用。资源操作幂等受理后由唯一 reconciler 收敛，恢复核验不依赖会话存在。

## 理由与恢复边界

资源恢复只有一个 reconciler owner，短受理避免长 HTTP 等待成为另一套任务状态机。完整 refs 缺失或损坏需要人工核验，不能猜默认名字或创建新身份。

原始会话迁移不改写；Down 的空 schema 不恢复被删平台会话。原生历史、持久卷和配对不在平台会话表范围。版本配套与 DB 备份/回退步骤归 [运维手册](../operations/ops-runbook.md)。

## 后果与验证边界

CP 不恢复或重放已失去实例的活动 Run。环境的 `running` 表达平台可证明的资源与通道事实，Run 的 `running` 源自 Runner 的 ready。原生历史恢复和 AP 自定义会话接手各自通过对应客户端验收。
