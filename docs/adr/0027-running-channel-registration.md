# ADR 0027: 运行中容器的 IPC 连接登记归 reconciler

- **状态**：Accepted

## 背景

运行中环境的通道登记由资源 reconciler 在同一环境锁内组织，连接健康等待与登记意图分开。

CP 重启后，worker 可能一直 running，但进程内的连接登记已经丢失。若只在 creating/wake 路径注册，健康资源会长期没有运维通道；若在环境锁外依据陈旧列表补登记，又可能在 release/purge 后复活凭据和连接。

## 决策

1. running 容器的连接登记意图归 reconciler：容器锁内、重读状态后调用 `Attach`。`Attach` 幂等；handle 已存在则不做任何事，断线由 workerops 循环重连。
2. `RuntimeRegistrar` 契约包含 `Attach`。无远程通道的 unavailable 实现显式返回 `ErrRuntimeUnavailable`，不报告连接成功。
3. `Attach` 不等待健康。创建、wake 与 failed 轻路径仍通过 `Register` 等待健康证明后才迁移状态。
4. running 缺失连接不调用 Resume 或额外的资源恢复链；正常资源对拍职责不变。workerops 仍通过既有 GetOrCreate 获取 owned IPC token；这不允许 released/purged 实例重新登记。
5. 启动后首轮对拍立即执行，不等待 ticker。首轮 `ListContainers` 失败后按既有对拍周期重试（`DefaultReconcileInterval` 为 60 秒），实际开始时间还受上一轮执行及容器锁等待影响。

## 替代方案与取舍

- **只在创建/wake 时注册**：入口少，但遗漏 CP 重启后的 running 环境。
- **启动时锁外批量注册，等待全部连接健康**：恢复快照直观，却存在状态竞争，并让单个不可达 worker 阻塞其他登记。
- **reconciler 锁内重读后 Attach，健康等待只用于状态迁移**：采用。复用唯一资源 owner 和已有重连循环，接受登记结果异步可见。

## 理由

通道登记由资源所有者在环境锁内组织，避免陈旧快照在 release/purge 后复活连接或凭据。`Attach` 不等待健康，避免单个不可达实例阻塞对拍；状态迁移仍由 `Register` 提供健康证明。通道与资源职责见 [ADR 0005](./0005-ipc-deploy-transport.md)、[ADR 0018](./0018-retire-cp-sessions.md)。

## 代价 / 风险

- 正向：陈旧快照无法在 release/purge 之后复活通道或凭据；首轮对拍即补齐登记。
- 负向：登记结果不在启动路径同步可见，需通过 runtime 快照观察；列表失败后的补登记等待后续对拍。
- 运营：通道登记不改变已保存资源身份或 HTTP/IPC 契约。

## 实现

[资源对拍](../../internal/controlplane/environment/reconciler.go)组织登记，[通道管理](../../internal/controlplane/adapters/workerops/manager.go)维护实际连接。

