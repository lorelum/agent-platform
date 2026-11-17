# ADR 0008: control-plane 单副本常驻部署

- **状态**：Accepted

## 背景与约束

CP 持有环境期望态并持续收敛资源，不能依赖人工保持本地进程在线。生产部署需要固定身份、持久 DB、受控网络和可追踪镜像，同时避免开发态与集群态同时写同一平台。

SQLite、环境操作锁和资源 reconciler 的一致性范围都是单一 CP；增加 Deployment replicas 并不会自动获得协调或故障接管能力。

## 设计

生产 CP 运行在集群内单副本 Deployment，使用 Recreate、SQLite PVC 和同一资源 reconciler；任何时刻仅允许一个写者操作该 DB 与环境期望态。不提供多副本 HA 或常态 host/集群双写形态。

部署态使用投影 ServiceAccount 认证，客户端和日志读取按文件跟随 token 轮换；worker 运维仅使用 [ADR 0005](./0005-ipc-deploy-transport.md) 的认证 TCP 通道。开发态未配置 Kubernetes 时可运行本地 HTTP/DB，但不启动 TS 子进程，也不提供 worker 运维通道。显式认证配置必须完整且互斥，不能静默降级。API 为集群内 Service，Paseo vhost 为独立代理监听。

## 替代方案与取舍

- **宿主长期运行二进制**：调试直接，但部署、身份与重启恢复脱离集群治理；仅保留明确开发用途。
- **多个 CP 副本共享 SQLite/PVC**：表面提高可用性，却没有跨进程操作锁和资源写者协调，不采用。
- **集群单副本 + Recreate + PVC**：采用。让程序、认证和网络边界进入同一部署体系，接受发布及重建期间 API/代理不可用。

## 理由与恢复边界

常驻部署统一资源和日志运维，避免手工二进制与静态认证桥接成为生产真源。SQLite 仍是单点，CP 重建会造成 API/代理窗口，但不等于 worker 数据丢失。

DB 备份需遵守 WAL 一致性；回退先停止当前写者，恢复匹配 DB/镜像再启动，不能只复制活跃主文件。静态部署、字段所有权和发布链见 [ADR 0016](./0016-static-plane-into-gitops.md)，实际参数以 `internal/settings/` 及 infra-gitops 为准。

## 运行后果

Recreate 不代替维护时确认旧进程已经退出；备份、恢复和回退仍须控制单写者。PVC 可挂载也不证明 DB 内容、迁移序列与当前程序匹配。只有出现明确可用性目标和相应的存储/协调设计时，才重新评估多副本。
