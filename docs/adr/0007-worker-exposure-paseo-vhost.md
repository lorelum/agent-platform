# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 背景与约束

每个 worker 都需要稳定的原生客户端地址，但按 worker 创建独立 DNS 记录、Ingress 和平台路由表会复制生命周期状态。创建、释放和删除都必须与外部路由同步，增加残留入口与错误目标的风险。

原 Host 必须在入口到 Central 的转发中保留。CP 只接受从实例 ID 和部署域后缀派生的 Host。实例归属、状态和连接密码由 CP 现有的 SQLite 记录及逐实例 Secret 提供。

## 设计

私有 Traefik 通配入口把连接送到一个 Central Paseo。Central 使用原版客户端握手，通过 [私有 mTLS 准入接口](../../contracts/http/paseo-admission.yaml) 发送 Host 和密码。CP 验证密码、实例归属、账号和当前 Pod，返回该 Worker 的稳定身份、实际安装的 provider、权限和经核验的执行目标。创建后即可准入，域名和密码沿用现有详情入口。

每次新连接都需要 CP 准入。Central 按 Worker ID 隔离会话状态，执行时使用与 Pod UID 绑定的 mTLS 目标。已准入的连接不设 CP 到期时间，也不周期性回查 CP，因此 CP 短时故障不会因授权到期中断已有连接。密码、账号或归属变更在后续准入时生效，已有连接可能继续访问。Release 停止旧 Pod 并撤下目标，只有显式 Wake 恢复算力。

Central 接收同一私有 mTLS 接口的 Worker 状态流。CP 复用 WorkerOps 连接状态和生命周期写入结果。确认 Release 或旧 Pod 不再可用时，Central 关闭该 Host 的连接，由客户端原生重连。单独失去 WorkerOps 运维观测不证明执行连接失效。状态流断开时继续服务已准入的连接，恢复后读取当前状态。AP 确认永久删除后，Central 等该 Host 的写入收尾，再删除持久目录和暂停队列。Release 与换代保留持久目录和队列。

## 理由与风险

域名从现有 CP 登记派生，避免创建或删除实例时同步另一份路由和身份清单。客户端连接只经过入口与 Central，CP 只参与授权及生命周期。Central 重启中断所有客户端连接。保留的会话和回执按 Worker 恢复，结果无法确认的在途请求报告 `unknown`。

CP 对 `purged-workers` 的“无此行”答复只在权威库连续、完整时成立。**禁止把较旧的 CP SQLite 与较新的 Central 数据卷直接联网恢复。** 恢复前停 Central（仅封外部入口不会停止其后台清理）和所有写者；离线对齐同一静止点的 CP、Central 与原生卷/身份备份。仅当每个保留 Host 都有对应实例或有独立的永久删除记录时才允许重新连接；无法解释的缺行保持离线保全数据，不用当前空表推断已 Purge。

旧部署的实例通过集群维护迁移原身份和持久卷。迁移先停止旧写者，验证原 `serverId` 和历史，再开放入口。回切以实际恢复旧、新 Agent 的历史为准。
