# 网关与临时执行运维

本文汇总独立 LLM 网关（三协议入口、预置组与轮换）以及 Pi 临时执行（镜像映射、任务环境准入、Execution 限额/清理与协议升级）的现行运维规范。返回[运维总入口](ops-runbook.md)。

---

## LLM 网关运维（ADR 0003 / 0019 / 0021 / 0022）

### 入口与鉴权边界

| 端口 | 用途 | 鉴权与暴露要求 |
| --- | --- | --- |
| `:8080` | 常驻 Worker 数据面（Responses / Chat / Messages 三协议及 `/v1/models`） | 无调用 token，仅允许获准常驻 Worker 标签经 ClusterIP 访问；禁止 execution Pod、CP 或公网访问 |
| `:8081` | 管理面（配置/预置组读写、执行授权登记） | 管理 Bearer 鉴权，仅限 CP 访问 |
| `:8082` | 临时执行数据面 | 逐请求临时执行授权令牌，仅允许 `agent-executions` 命名空间访问 |

- 网关配置仅来自 Kubernetes Secret（不提供静态文件启动），Deployment 使用 `strategy: Recreate`。三个协议默认槽均可为空，未配置协议请求返回 `503 protocol_not_configured`；`/healthz` 200 不代表上游推理可用。
- **管理写与 persist-first 确认**：写入统一走 `/v1/gateway/protocols/{protocol}/config` 与 `/v1/gateway/protocols/{protocol}/upstreams/{alias}/activate`（管理面对应 `/admin/protocols/{protocol}/*`）。CP 只支持 persist-first 网关，写成功须带有效 confirmation；超时或结果未知时仅回读核对，不自动重放。
- **预置组 CRUD 与密钥轮换**：`POST /v1/gateway/upstreams/{alias}` 新建（201，重名 409），`PATCH /v1/gateway/upstreams/{alias}` 编辑（缺省/`null` 保留原 key，空串 400）。**修改预置组凭据不自动更新已激活的协议默认槽**——轮换后须对每个引用该组的协议分别重新 `activate`。
- **升级与 Recreate 窗口**：网关 `Recreate` 会短暂中断 `:8080`/`:8082` 并清空内存临时执行授权。升级或重启前应停止受理新 execution 并等待在途任务结束；重启后网关 `instanceId` 变化，旧 execution 令牌失效，CP 自动终止旧任务为 `authorization_lost` 且不重签。升级通常按「冻结管理写 → 升级网关 → 升级 CP/UI → 核验后解冻」，回退逆序（先退 CP/UI 再退网关）。

---

## Pi 临时执行运维（ADR 0020）

### 1. Pi 运行时镜像映射

`framework_images` 仅接受有实际执行消费者的 `pi` 项（指向已通过 main CI 与 `release-retag` 的 `pi-runtime:baseline-vX.Y`），CP 在准入/受理时解析为固定 `linux/amd64` digest。离线初始化或恢复命令（须先停写并备份 DB）：

```bash
control-plane --configure-worker-image=pi \
  --image-repository="$REPOSITORY" --image-tag="$TAG" --db=/data/control-plane.db
# 明确覆盖旧值时追加：--overwrite-worker-image
```

### 2. 任务环境登记与组合准入

**启用前置**：
- 部署方在外部 GitOps / 静态清单中准备独立 `agent-admission` 命名空间，并配置覆盖全部探针 Pod 的 **deny-all NetworkPolicy**（同时阻断 Ingress 与 Egress 含 DNS）；CP 在准入前校验策略存在且无任何放行规则，缺失或放宽即失败关闭。
- CP ServiceAccount 在 `agent-admission` 拥有 `pods`（create/get/delete）与 `networkpolicies`（list）权限；如使用私有镜像仓库，各命名空间（`agents`、`agent-admission`、`agent-executions`）的 ServiceAccount 需配置有效的镜像拉取 Secret（`imagePullSecret`）。CP 通过 `DOCKER_CONFIG=/var/run/agent-platform/registry` 只读挂载 `config.json` 检查私有镜像元数据（不带 credential helper）。
- 同时配置 `CONTROL_PLANE_ADMISSION_NAMESPACE` 与逗号分隔的 `CONTROL_PLANE_ENVIRONMENT_REGISTRIES`（如 `ghcr.io/example/tasks/`，必须带尾 `/`）；只配其一启动失败关闭。

**登记与重新准入**：
- `PUT /v1/environments/{name}` 接收规范 SHA-256 digest 镜像与依赖映射；准入 Pod 以非 root UID 10001、drop ALL、只读根文件系统挂载只读 Pi 运行时镜像卷，执行 `node --version`、`pi --version`、`bash -c true`（deadline 120 秒）。
- 升级 Pi 运行时后，旧环境/新运行时组合不会自动生效，需调用 `POST /v1/environments/{name}/admission` 重新准入。探针错误会覆盖该组合之前的成功记录，但不影响已受理 execution 的固定快照。
- CP 异常退出可能遗留准入探针 Pod；恢复后按标签 `app.kubernetes.io/name=ap-environment-admission` 检查清理，再重新发起准入。启用前务必在真实集群验证 `agent-admission` 的 NetworkPolicy 实际阻断 DNS/公网/网关/API Server。

### 3. Execution 凭据、固定限额与清理

- **独立凭据与产物卷**：同时设置 `CONTROL_PLANE_EXECUTION_TOKEN`（≥32 字节且不得等于 `CONTROL_PLANE_TOKEN`，来自集群 Secret）与 `CONTROL_PLANE_EXECUTION_CALLER_ID`，以及独立的产物 PVC 挂载 `/var/lib/agent-platform/executions`（不与 SQLite 共用）和完整 digest 形式的 `CONTROL_PLANE_EXECUTION_CP_IMAGE`（`repository@sha256:...`）。启动时核验网关 `instanceId`（30 秒重试预算，认证失败立即退出 fail-closed）。发布时人工核验 CP 部署镜像与该配置 digest 一致。
- **固定限额（代码常量，超限直接 429 不排队）**：单 execution 最多 8 模型 / 10000 请求 / 并发 8；同时活跃 execution ≤ 4；输入压缩包 ≤ 64 MiB、5000 条目、单文件 ≤ 64 MiB、展开 ≤ 256 MiB（tar 解析预算含头与尾块）；收集产物 ≤ 2000 条目、单文件 ≤ 8 MiB、总计 ≤ 32 MiB（清单响应 ≤ 1 MiB）；产物卷总容量 8 GiB，每个活跃 execution 预留 48 MiB。
- **超时与取消**：`timeoutSeconds` 范围 `1..3600` 秒（Pod deadline 另加 30 秒清理宽限，网关授权不顺延）；`cancel` 仅持久化首次 `cancelRequestedAt`，终止事实以 kubelet 状态为准。
- **保留与崩溃清理**：产物自终止起保留 24 小时（到期返回 `410 EXECUTION_ARTIFACT_EXPIRED`），记录保留 7 天（到期返回 404）；每小时先删过期产物再删记录。CP 启动提供服务前同步清理所有无 DB 引用的残留文件；清理阶段校验 Pod UID precondition，遇到 UID/spec 归属冲突保持 fail-closed 交由人工核查。

### 4. 执行 Pod 协议升级

`inputs` / `collector` 必须固定使用创建时的 CP 镜像 digest，与 CP 之间的签名协议目前仅支持 `v1`（未知版本拒绝）。**若升级会改变签名协议版本且不保持向后兼容**，升级前必须先停止受理新 execution、等待所有在途 execution 终止并完成产物收集与资源清理后再升级 CP；协议未变时不受此限。回退前同样须停受理并排空在途任务，不得对运行中数据库执行 `goose down`。
