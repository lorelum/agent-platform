# control-plane 常驻部署验收

> **历史基线快照（`baseline-v2.3`）**：文末测量对应早期 CP 常驻迁移（含已退役 `router` 探针），仅作留档，不代表当前发布或拓扑。

CP 以单副本 Deployment、Recreate、in-cluster ServiceAccount 和 `/data` PVC 运行；静态对象由部署方的外部 GitOps / 静态清单管理。操作与一致性恢复见[基线说明](../../deploy/baseline/README.md)，跨集群边界见[迁移验收](rke2-migration.md)。

## 当前验收方法

- 核对实际镜像、UID/GID/fsGroup 1000、ServiceAccount、RBAC、Secret 引用和 PVC 归属，不读取 Secret 值。
- 确认只有一个 SQLite 写者；验证 `/healthz` 与 `/readyz`，另行验证 worker 认证 IPC。readyz 不证明 worker 或原生会话健康。
- 从 Service 访问管理 API，从真实客户端验证私有域名与 Paseo 连接；不恢复宿主 CP/manual Endpoints 作为部署回退。
- 在批准的维护窗口验证 Pod 替换、release/wake 和数据/身份保留；检查 Flux 不干扰显式零副本维护。
- 回退恢复匹配版本的数据库和镜像，保持单写者、原 PVC 和身份。单独核对 schema 与 Secret 兼容性，不能只回退镜像。

## 有限测量证据

`baseline-v2.3` 的常驻迁移对象曾以 Recreate、ServiceAccount、`control-plane-data` PVC 和 UID/GID/fsGroup 1000 运行；停写 checkpoint 返回 `0|0|0`，迁移后 SQLite 可读写。router 切到 Pod selector 后探针返回 200。

该测量对应当时部署，不证明当前镜像、RKE2 集群或 worker 恢复已验收。当前发布须按上节重新取证。
