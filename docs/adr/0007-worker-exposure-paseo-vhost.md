# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 背景与约束

每个 worker 都需要稳定的原生客户端地址，但按 worker 创建独立 DNS 记录、Ingress 和平台路由表会复制生命周期状态。创建、释放和删除都必须与外部路由同步，增加残留入口与错误目标的风险。

原 Host 必须在入口到 Central 的转发中保留。CP 只接受从实例 ID 和部署域后缀派生的 Host。实例归属、状态和连接密码由 CP 现有的 SQLite 记录及逐实例 Secret 提供。

## 设计

私有 Traefik 通配入口把连接送到一个 Central Paseo。Central 使用原版客户端握手，通过 [私有 mTLS 准入接口](../../contracts/http/paseo-admission.yaml) 发送 Host 和密码。CP 检查独立密码、实例归属、账号和当前 Pod，返回该 Worker 的稳定身份和短时执行授权。创建后即可准入，域名和密码沿用现有详情入口。

会话授权绑定原 `serverId`、当前 Pod UID、权限及到期时间。Central 以 Worker ID 隔离会话状态，并使用 Pod UID 绑定的 mTLS 目标执行。CP 每次准入和续期均从已验证的固定组合返回实际安装的 provider，不能用全局候选组合代替。续期复核密码 Secret UID、账号修订和目标。Central 收到明确拒绝时关闭对应连接并停止使用授权。CP 无法响应或明确报告瞬时故障时，已有授权只保留到原期限，新连接失败。未知验证失败不按瞬时故障处理。Release 停止旧 Pod 并撤下目标，只有显式 Wake 恢复算力。

## 理由与风险

域名从现有 CP 登记派生，避免创建或删除实例时同步另一份路由和身份清单。客户端连接只经过入口与 Central，CP 只参与授权及生命周期。Central 重启中断所有客户端连接。保留的会话和回执按 Worker 恢复，结果无法确认的在途请求报告 `unknown`。

旧部署的实例通过集群维护迁移原身份和持久卷。迁移先停止旧写者，验证原 `serverId` 和历史，再开放入口。回切以实际恢复旧、新 Agent 的历史为准。
