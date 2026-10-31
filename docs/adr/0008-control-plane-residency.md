# ADR 0008: control-plane 单副本常驻部署

- **状态**：Accepted

## 设计

生产 CP 运行在集群内单副本 Deployment，使用 Recreate、SQLite PVC 和同一资源 reconciler；任何时刻仅允许一个写者操作该 DB 与环境期望态。不提供多副本 HA 或常态 host/集群双写形态。

部署态使用投影 ServiceAccount 认证，客户端和日志读取按文件跟随 token 轮换；开发态无 Kubernetes 配置时使用 stdio。显式认证配置必须完整且互斥，不能静默降级。API 为集群内 Service，Paseo vhost 为独立代理监听。

## 理由与恢复边界

常驻部署统一资源和日志运维，避免手工二进制与静态认证桥接成为生产真源。SQLite 仍是单点，CP 重建会造成 API/代理窗口，但不等于 worker 数据丢失。

DB 备份需遵守 WAL 一致性；回退先停止当前写者，恢复匹配 DB/镜像再启动，不能只复制活跃主文件。静态部署、字段所有权和发布链见 [ADR 0016](./0016-static-plane-into-gitops.md)，实际参数以 `internal/settings/` 及 infra-gitops 为准。
