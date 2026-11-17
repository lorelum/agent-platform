# ADR 0005: IPC TCP、单活跃连接与健康分层

- **状态**：Accepted

## 背景与约束

运维效果必须发生在实际 worker 内。CP 本地 TS 子进程没有业务消费者，也不能证明 worker 的原生文件和加载结果；保留其启动与监督只会形成第二套无效运行前置。因此 CP 只连接 worker TCP，不拥有本地 stdio 执行端。

一个 worker 同时接受多个控制连接会使非幂等文件/加载操作交错；但先驱逐旧连接再验证新连接，又允许未认证流量打断正常运维。连接所有权与资源生命周期必须分开。

## 设计

Go 与 `workers/ops-runtime` 使用 `contracts/ipc/worker-ops.schema.json` 的 NDJSON JSON-RPC，CP 主动拨号 worker Service TCP :4600。Kubernetes 提供 owned IPC Secret 和资源地址；未配置实际 worker 通道时，相关运维能力明确不可用，不以本地子进程代替。MCP 等原生工具的 stdio 不属于 CP 运维传输边界。

hello 严格核对 protocolVersion，非版本协商；认证和 hello 成功即通道注册。单 worker 只允许一个已认证业务连接，新认证成功才驱逐旧连接，未认证流量不能驱逐。协议不承载 CP 会话治理；同一兼容版本内的演进纪律不构成跨版本兼容承诺。

IPC token 为独立 owned Secret。控制面经 Kubernetes 读取，worker 经 Secret 投影使用；不入普通 DB 或日志。新连接认证成功再替换旧连接，不保证在途 RPC 无损；非幂等操作失败不能盲目重放。release 可撤销 IPC token，稳定 Paseo 身份不随之撤销。

## 替代方案与取舍

- **集群中也由 CP spawn 执行端**：进程管理直接，但执行位置不在实际 worker，无法作为原生文件效果和加载的证据。
- **多客户端并发业务连接**：连接可用性较高，却要求额外的操作仲裁与恢复体系；当前不采用。
- **共用 NDJSON 契约，认证后单连接接管**：采用。旧连接只在新认证成功后被替换，仍接受在途 RPC 可能未知而非无损迁移。
- **TLS 运维通道**：可提供传输加密，但不是当前部署契约；现有 TCP 方案依赖受控网络，不能将 Bearer 认证描述为链路加密。

## 所有权与风险

workerops 只报告通道健康，不写环境生命周期状态。reconciler 在环境锁内决定登记意图，见 [ADR 0027](./0027-running-channel-registration.md)；创建/恢复需健康证明后再迁移状态，released 不接受迟到登记。

TCP 不带 TLS，限定集群可信网络；token 持有者可以驱逐当前连接。Secret 投影最终一致，不承诺固定收敛时间。CP 的命名空间级 Secret 权限属于资源管理者信任，不是按 worker 隔离；Secret 存储加密由集群治理，不能假定天然加密。

## 运行后果

版本不匹配、认证失败、连接不健康与资源状态不同，必须分别报告。IPC token 轮换和重连不能自动重放已派发的非幂等效果；恢复需要从领域回执与真实文件/原生结果核账，而不是从 socket 重连成功推断完成。
