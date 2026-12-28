# LLM 网关运维与旧 Pi 服务升级前置

本文说明 LLM 网关的入口、预置组、密钥轮换和升级窗口，以及从仍运行旧 Pi 临时执行服务的版本升级前必须完成的清理。返回[运维总入口](ops-runbook.md)。

---

## LLM 网关运维（ADR 0003 / 0019 / 0021 / 0022）

### 入口与鉴权边界

| 端口 | 用途 | 鉴权与暴露要求 |
| --- | --- | --- |
| `:8080` | 常驻 Worker 数据面（Responses / Chat / Messages 三协议及 `/v1/models`） | 无调用 token，仅允许获准常驻 Worker 标签经 ClusterIP 访问；禁止 Sandbox Pod、CP 或公网访问 |
| `:8081` | 管理面（配置/预置组读写、执行授权登记） | 管理 Bearer 鉴权，仅限 CP 访问 |
| `:8082` | AP Sandbox 的可选模型数据面 | 逐请求校验临时授权；仅向允许模型出口的沙箱放行，不向公网暴露 |

- 网关配置仅来自 Kubernetes Secret（不提供静态文件启动），Deployment 使用 `strategy: Recreate`。三个协议默认槽均可为空，未配置协议请求返回 `503 protocol_not_configured`；`/healthz` 200 不代表上游推理可用。
- **管理写与 persist-first 确认**：写入统一走 `/v1/gateway/protocols/{protocol}/config` 与 `/v1/gateway/protocols/{protocol}/upstreams/{alias}/activate`（管理面对应 `/admin/protocols/{protocol}/*`）。CP 只支持 persist-first 网关，写成功须带有效 confirmation；超时或结果未知时仅回读核对，不自动重放。
- **预置组 CRUD 与密钥轮换**：`POST /v1/gateway/upstreams/{alias}` 新建（201，重名 409），`PATCH /v1/gateway/upstreams/{alias}` 编辑（缺省/`null` 保留原 key，空串 400）。**修改预置组凭据不自动更新已激活的协议默认槽**——轮换后须对每个引用该组的协议分别重新 `activate`。
- **升级与 Recreate 窗口**：网关 `Recreate` 会中断 `:8080`/`:8082` 并清空内存临时授权。升级或重启前暂停新模型任务并等在途推理结束。重启后网关 `instanceId` 变化，原授权失效；Sandbox 不补签或重放，已就绪的现场仍可读日志、导出或删除。升级通常按「冻结管理写 → 升级网关 → 升级 CP/UI → 核验后解冻」，回退逆序（先退 CP/UI 再退网关）。

---

## 从启用了旧 Pi 服务的版本升级

仓库退役不等于站点排空；本文不证明任何站点已停用。新 CP 不再受理旧 `/v1/executions*`、`/v1/environments*` 与 `/v1/framework-images*`，也不会从旧记录接管执行、收集、交付或清理。按 [#576 §4.2](https://github.com/lorelum/agent-platform/issues/576) 在每个站点完成以下步骤，才能升级：

1. **在旧版本停止新受理。** 盘点调用方、入口、旧执行与准入命名空间、独立产物卷和外部部署配置。停止旧调用方的提交，并在现有入口策略阻断新的启动请求 `POST /v1/executions` 和新的任务环境准入；保留查询、取消、下载以及在途组件与旧 CP 的通信。**不要直接清空 `CONTROL_PLANE_EXECUTION_TOKEN`、移除旧 CP 的网关凭据或停止旧 CP**：旧版本借此启动恢复和清理，提前停掉会留下未终止任务、授权或资源。
2. **在旧版本排空在途和清理责任。** 等待所有受理任务终止、收集与交付得出结果，并确认旧 Pod、专用 Secret 和网关授权均已回收；核对孤儿资源、旧准入探针与挂起的清理记录。仅看到任务终止或 Pod 消失不算完成。遇到归属冲突或未完成的清理，保持旧版本和隔离策略、暂停升级。不要提前将旧 collector 所用命名空间强切到 PSA `restricted`。
3. **处置保留产物并备份。** 在旧版本仍可读取时交付或备份尚需保留的产物，并按原策略确认其余产物已到期或已获准处置。按[存储升级与恢复](storage-upgrades.md)保全一致的 SQLite 副本、配套产物 PVC、旧镜像 digest 与所需配置和凭据。旧表和已发布迁移均原样保留，新 CP 不清除旧数据；产物字节在独立卷，不会随数据库备份恢复。回退窗口内保留可读副本及旧版本恢复所需材料，按原版本核对；不在运行库执行 `goose down`。
4. **排空确认后切换。** 只有部署方确认前三步完成后，才切换 CP/UI，并在外部 GitOps 或静态清单中退役旧专用配置、准入设施与资源；回退窗口未结束前不得销毁回退所需数据。保留共享网关 `:8082`、`/admin/executions/...` 的登记与撤权及网关实例身份，这些仍由 Sandbox 使用。[Sandbox 接入指南](sandbox.md)描述不同的现场 API，不兼容或接管旧产物。
