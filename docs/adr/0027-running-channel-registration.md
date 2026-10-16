# ADR 0027: 运行中容器的 IPC 连接登记归 reconciler

- **状态**：Accepted（Issue #289 已对齐方向；实现随 #289 PR 合入）
- **日期**：2026-10-16
- **决策者**：项目维护者
- **关联**：Issue #289；ADR 0005（决策 5 通道健康分层）；ADR 0006（released 语义）；ADR 0018（资源恢复单一 owner）

## 背景

### 问题

控制面重启后，`workerops.Manager` 内存中没有 running 容器的 handle。基线由 `resident.RestoreRunning` 在启动时读取 running 快照并串行 `Register`：它不经容器锁、不重读状态，首次列表失败后不再补登记，且每个不可达实例串行阻塞 15 秒。release 与该快照交错时，迟到的注册可重建 handle 并复活已撤销的 owned IPC Secret（静态推断，未在生产观察到）。

### 约束

- 登记缺失不得触发 Resume 等保留资源恢复或 failed→running 迁移。连接循环既有的 IPC token 获取语义保持不变。
- 连接维护只属于 workerops；lifecycle 只决定容器是否应持有通道。
- 不新增后台循环、队列、goroutine 池或恢复框架。

## 考虑的选项

### A：保留启动旁路，并让它进入容器锁并重读状态

- 方案：`RestoreRunning` 在锁内重读状态后再登记，失败后重试。
- 缺点：仍是第二个登记入口，与对拍形成双真源；重试循环是新机制；登记路径仍含健康等待。

### B：放宽 `RetryRegister` 的状态条件，对 running 复用

- 方案：`RetryRegister` 接受 running。
- 缺点：`RetryRegister` 执行 Resume、token 恢复、资源对拍与 failed→running，登记缺失会升格为资源恢复。否决。

### C：对拍补登记意图，健康等待分离（采用）

- 方案：删除 `RestoreRunning`。reconciler 在容器锁内、读到 running 后调用 `RuntimeRegistrar.Attach`，它只启动后台连接、不等待健康。`Register` 的健康等待只保留给创建、wake 与 failed(runtime_unavailable) 轻路径。
- 缺点：通道就绪不在启动时同步确认，需通过 runtime 快照观察。

## 决策

1. running 容器的连接登记意图归 reconciler：容器锁内、重读状态后调用 `Attach`。`Attach` 幂等；handle 已存在则不做任何事，断线由 workerops 循环重连。
2. `RuntimeRegistrar` 契约包含 `Attach`。无远程通道的 unavailable 实现显式返回 `ErrRuntimeUnavailable`，不报告连接成功。
3. `Attach` 不等待健康。创建、wake 与 failed 轻路径仍通过 `Register` 等待健康证明后才迁移状态。
4. running 缺失连接不调用 Resume 或额外的资源恢复链；正常资源对拍职责不变。workerops 仍通过既有 GetOrCreate 获取 owned IPC token；这不允许 released/purged 实例重新登记。
5. 启动后首轮对拍立即执行，不等待 ticker。首轮 `ListContainers` 失败后按既有对拍周期重试（`DefaultReconcileInterval` 为 60 秒），实际开始时间还受上一轮执行及容器锁等待影响。
6. 删除 `RestoreRunning` 及其测试，不保留双真源。

## 理由

- ADR 0005 决策 5 规定 workerops 只报告通道、不写容器状态。本决策补足“谁让 running 容器重新获得通道”，并让该动作与 release/purge 在同一容器锁内串行。
- 登记意图与健康等待分开，使对拍不因单个不可达实例阻塞，同时保留状态迁移的健康证明。
- ADR 0018 确立资源恢复只有一个 owner；本决策把同一原则用于连接登记。

## 代价 / 风险

- 正向：陈旧快照无法在 release/purge 之后复活通道或凭据；首轮对拍即补齐登记。
- 负向：登记结果不在启动路径同步可见，需通过 runtime 快照观察；列表失败后的补登记等待后续对拍。
- 运营：无数据迁移，无 HTTP、IPC 或 DB 契约变化。回退 = revert PR。

## 何时重新评估

- 出现要求启动时同步确认全部通道健康的运维门禁。
- 60 秒对拍周期造成的补登记延迟不可接受。

## 证据与关联

- Issue #289；`internal/resident/reconciler.go`（`attachRunning`）；`internal/workerops/manager.go`（`Attach` / `Register`）；`internal/resident/connection_attach_test.go`。
