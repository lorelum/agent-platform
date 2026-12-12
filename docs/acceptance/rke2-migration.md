# 集群迁移与恢复验收

> **历史割接记录与通用迁移参考**：文末测量仅对应 `baseline-v2.18` 割接快照，不代表当前发布或拓扑已验收。

静态期望态由部署方的外部 GitOps / 静态 K8s 清单与 Flux 管理；部署入口见[基线说明](../../deploy/baseline/README.md)。本页不提供手工 apply 静态 manifest、节点级镜像凭据或旧 session 唤醒命令。

## 迁移前提

- 明确迁移范围：SQLite、worker 数据卷、Paseo Central 数据、Paseo 身份与客户端配对分别确认。仅迁 SQLite、重新供给 worker 不等于保留工作区或原生状态；未经用户确认不得据此丢弃 PVC。
- 目标 namespace、有效 `ghcr-pull`、ServiceAccount/RBAC、存储类及业务 Secret 先就位。镜像凭据按部署方的私有镜像仓库指引配置，不从节点注册表复制旧 token。
- 业务 Secret 经受限管理渠道迁移，清除源对象 UID/resourceVersion/managedFields 等集群元数据；不输出、不落普通文件、不提交 Git。共享上游组、实例凭据、身份与 Central/Bridge 5 组 mTLS Secret 分别核对，不只迁移三个固定名称的 Secret。
- 核对内网 DNS、私有 Traefik、通配证书 `agents-agent-internal-tls` 和 `paseo-central`。从真实客户端访问随机未使用子域，预期到达 Traefik 404，再验证实际 worker；本机 DNS/HTTP fixture 不能证明客户端链路。
- 网关 HTTP 上游使用受支持的服务域名及端口；配置校验与 NetworkPolicy 可达性分别验收，不把配置保存当作数据面可用。

## 单写者与一致性

1. 冻结管理写，协调暂停相关 Flux 调谐，停止旧 CP，确认没有第二个 SQLite 写者。
2. 使用 SQLite backup API，或停写并完成 `PRAGMA wal_checkpoint(TRUNCATE)` 后备份。不能只复制活跃主文件。记录完整性校验、对象数量和摘要，不记录凭据。
3. 在目标 CP 零副本时恢复数据库和配套持久资源；先确认 PVC 归属、UID、挂载与 UID/GID 1000 访问权限，再启动唯一 CP。
4. 按固定环境登记逐项核对组合、角色卷、身份、共享连接和选择；缺失资源失败关闭，不新建空卷或新身份冒充恢复。生命周期操作使用当前控制面接口，不能用旧 session 创建恢复环境。
5. 分别验证 API、IPC、原生客户端、模型目录与获准的推理请求，以及 release/wake 后数据和身份保持。`readyz` 只证明控制面数据库可用。

## 回退边界

起写前可以在保持单写者的前提下中止并恢复原备份；起写后恢复旧库会丢失割接后写入，必须明确接受损失或 fix-forward。镜像回退不等于 schema、Secret、配对或 PVC 回退。保留匹配版本的数据库与镜像映射，不降迁移代替恢复，不删除原卷和身份。

旧集群、DNS 与证书可能服务其他业务，不随平台迁移自动销毁；退役需单独核对所有权与保留要求。

## 有限测量证据

RKE2 割接对象为 CP `baseline-v2.18`、网关 `v2.15`、worker `v2.17`：checkpoint 后数据库三方摘要一致且 integrity check 通过，记录为 3 worker Ready、9 PVC Bound、网关 `/v1/models` 返回 200，三个手机目标实连成功。该次选择只迁 SQLite、worker PVC 不迁，不能据此证明数据卷跨集群恢复。

这些测量仅对应上述镜像和割接对象，不证明当前发布、当前集群或新的迁移已通过。现行部署须重新取得相应证据。
