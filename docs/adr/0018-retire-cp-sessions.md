# ADR 0018: CP 资源治理与独立 worker 唤醒

- **状态**：Accepted

## 背景与约束

Paseo/原生客户端已经拥有真实交互与历史；CP 再维护 session/turn 和事件重连，会形成第二份可能陈旧的会话解释。资源恢复因此应与创建会话分离，唤醒 worker 不能隐含启动或续接用户任务。

恢复必须证明原数据与身份仍在。只看环境名称或缺少部分引用就走首次供给，会把空环境伪装成原环境，造成静默数据与配对丢失。

## 设计

Paseo/原生客户端拥有常驻交互、thread/turn/session 和原生历史。CP 不维护原生会话表、事件流转发或重连对账。临时执行是独立领域，见 [ADR 0020](./0020-pi-ephemeral-execution.md)。

`POST /v1/containers/{id}/wake` 只受理资源准备：released 在已有环境锁内重读并 CAS 到 creating，返回 202；creating 为 202、running 为 200 幂等，failed/deleting 拒绝，忙返回冲突。running 表示资源就绪与运维 IPC 握手，不表示原生推理健康。

恢复要求持久化完整 refs，以已保存角色引用核验全部保留资源、归属和挂载，再对拍配置/副本与注册。缺原数据卷明确失败，不创建空卷；恢复失败不降级为首次供给。只有真正首次供给允许创建数据卷；可撤销 IPC token 与稳定身份分别处理。

运维 IPC 使用严格版本契约，保留受限 status/文件效果/原生运维调用，不提供 session/start 兼容入口或任意命令。stdio 只提供基础 IPC，不 spawn 原生 app-server。

### AP 自定义 OMP Run

[#475](https://github.com/lorelum/agent-platform/issues/475) 的一次性任务由 CP 接受和派发。SQLite 保存账号私有的定义版本、来源请求键、对话和 Run ID、实际绑定版本及最终汇报。派发前固定目标 Pod 和当前授权 revision。受理后即使调用方退出，CP 仍负责查证和保存结果。SDK 进程、独立 cwd 和历史归 Worker，历史保留在 OMP 状态卷。

Run 复用 Worker bridge 的私网 4601 和 Pod 服务端 TLS。CP 用已有 Worker 签发根在内存签发短期 `run-control-plane` 客户端叶子，Worker 从服务端证书链加载公开根，并分别验证 Run 与 Central 的根、URI 和 `clientAuth`。Run 身份只进 Run 路由，Central 原生和终端身份沿用原入口。CP 同时核对 Service DNS、Pod UID 和签发记录中的叶子。这样可复用私网路由及 CP 现有的 Secret 权限，又保留两个入口各自的授权。见 [Worker Run 合同](../../contracts/agent-run/v1/protocol.md)。

Run 进程由 Worker bridge 监管，派发连接不拥有它。Runner 在独立 user/PID namespace 中读取 OMP 资产和模型投影，只有本次 Run 的目录可写。连接中断后，CP 查证原 Pod 和 Run ID。Worker 的持久记录可以证明终态，原实例消失或记录不足则保存 `unknown`，不重放。Pod 替换可以保留 SDK 历史，但本期不从历史恢复执行。

## 替代方案与取舍

- **CP 继续代理并登记会话**：可统一自有接口，但需要持续同步原生状态，并承担重连、历史与版本治理。
- **由客户端建会话顺带唤醒**：入口少，却将资源可用性绑定到特定交互客户端，失败语义混合。
- **原生拥有交互，CP 提供独立 wake**：采用。资源操作幂等受理后由唯一 reconciler 收敛，恢复核验不依赖会话存在。

## 理由与恢复边界

资源恢复只有一个 reconciler owner，短受理避免长 HTTP 等待成为另一套任务状态机。完整 refs 缺失或损坏需要人工核验，不能猜默认名字或创建新身份。

原始会话迁移不改写；Down 的空 schema 不恢复被删平台会话。原生历史、持久卷和配对不在平台会话表范围。版本配套与 DB 备份/回退步骤归 [运维手册](../operations/ops-runbook.md)。

## 后果与验证边界

CP 不提供活动 turn 的恢复或重放承诺。环境的 `running` 表达平台可证明的资源与通道事实，Run 的 `running` 源自 Runner 的 ready。恢复验证必须包含原卷/UID/身份、released 的零副本和迟到登记拒绝。真实客户端能否继续原生历史需另行取证。

若未来确需平台拥有交互契约，应重新定义数据真源、授权和恢复边界，不能以添加一个 session/start 兼容入口逐步绕过此分工。
