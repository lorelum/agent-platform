# ADR 0005: IPC 双传输、单活跃连接与健康分层

- **状态**：Accepted

## 设计

Go 与 `workers/ops-runtime` 使用 `contracts/ipc/worker-ops.schema.json` 的 NDJSON JSON-RPC。开发态 stdio 本地启动 TS；部署态 CP 主动拨号 worker Service TCP :4600。配置必须与 Kubernetes 模式匹配，非法组合拒绝启动；stdio 不启动原生 app-server。

hello 严格核对 protocolVersion，非版本协商；认证和 hello 成功即通道注册。单 worker 只允许一个已认证业务连接，新认证成功才驱逐旧连接，未认证流量不能驱逐。协议不承载 CP 会话治理；同一兼容版本内的演进纪律不构成跨版本兼容承诺。

IPC token 为独立 owned Secret。控制面经 Kubernetes 读取，worker 经 Secret 投影使用；不入普通 DB 或日志。新连接认证成功再替换旧连接，不保证在途 RPC 无损；非幂等操作失败不能盲目重放。release 可撤销 IPC token，稳定 Paseo 身份不随之撤销。

## 所有权与风险

workerops 只报告通道健康，不写环境生命周期状态。reconciler 在环境锁内决定登记意图，见 [ADR 0027](./0027-running-channel-registration.md)；创建/恢复需健康证明后再迁移状态，released 不接受迟到登记。

TCP 不带 TLS，限定集群可信网络；token 持有者可以驱逐当前连接。Secret 投影最终一致，不承诺固定收敛时间。CP 的命名空间级 Secret 权限属于资源管理者信任，不是按 worker 隔离；Secret 存储加密由集群治理，不能假定天然加密。
