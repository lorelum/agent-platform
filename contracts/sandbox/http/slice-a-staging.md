# AP Sandbox 公开 HTTP 暂存合同（切片 A · 无网现场）

> **暂存说明（零双份真源）**：本文在切片 A1（[#577](https://github.com/lorelum/agent-platform/issues/577)）冻结切片 A 公开无网 HTTP 合同，**不修改**现行 [control-plane.yaml](../../http/control-plane.yaml)。按 [契约导航](../README.md) 约定，A3/A4/A5 各自实现 Handler 时，在同一 PR 将对应章节移入 `contracts/http/control-plane.yaml`、生成 `web/src/api/types.ts`，并**删除本文对应字段定义段**，改链正式 OpenAPI。

- **适用范围**：仅离线（`network: "none"`）；拒绝模型能力与 `injectGateway: true`；不发布批次、网关或私有镜像直传假路由。
- **关联合同**：[CP ↔ daemon 协议 v1](../daemon/v1/protocol.md)、[切片 A 正反例](./slice-a-examples.md)、[ADR 0038](../../../docs/adr/0038-ephemeral-sandbox-domain.md)。

---

## 1. 认证、Caller 权限与存在性隐藏

- **专用认证**：所有 `/v1/sandbox*` 与 `/v1/sandboxes*` 端点仅接受专用 Caller Bearer（`Authorization: Bearer <sandbox-api-key>`）。CP 管理 Token、本地用户 Cookie 与旧 `ExecutionToken` 均返 `401 UNAUTHORIZED`。Sandbox 独立开关未启用时统一返 `503 SANDBOX_UNAVAILABLE`。
- **稳定归属**：`callerId`（`^[a-z0-9][a-z0-9._-]{0,63}$`）仅由服务端凭据映射决定，轮换 Key 不改归属与幂等域。
- **跨归属 `404` 优先级**：
  - **查回或操作已有资源的端点**（`GET/DELETE /v1/sandboxes/{sandboxId}`、`GET /v1/sandbox/create-keys/{createKey}`、`GET .../upload-keys/{uploadKey}`、`GET .../exec-keys/{opKey}`、`GET/POST .../execs/{execId}*`）：认证后优先校验目标资源/键存在且 `callerId` 匹配，再执行参数（`400`）、状态（`409`/`410`）或能力检查；不存在、已过期清理或归属他人均返完全同形的 **`404 SANDBOX_NOT_FOUND`**（`"sandbox not found"`）。
  - **新建类写入端点**：`POST /v1/sandboxes` 仅在当前 `callerId` 作用域按 `createKey` 查重，不要求新 `createKey` 预先存在；`POST /v1/sandboxes/{sandboxId}/uploads`、`POST .../exports`、`POST .../execs` 认证后优先校验父级 `sandboxId` 存在且属当前 `callerId`（不符即返 `404 SANDBOX_NOT_FOUND`），新 `uploadKey`/`opKey` 仅在父沙箱内查重，不要求预先存在。列表接口先按 `callerId` 过滤再分页。
- **`403` 边界**：仅用于不泄露他人资源存在性的配置/策略能力拒绝（如已认证 Caller 无权使用请求的 `resourceProfile`）。

---

## 2. 统一错误信封与错误码

非 2xx JSON 响应复用现行 [control-plane.yaml](../../http/control-plane.yaml) 的 `ErrorResponse` 结构（`{ "error": { "code", "message", "status", "traceId" } }`）；下表新增的 `SANDBOX_*` 错误码枚举由 A3/A4/A5 随各自实际发射该错误码的 Handler 增量加入 OpenAPI，不在 A1 提前写入未实现枚举。错误 `message` 脱敏，不泄露 Pod IP、Secret 名称/值、K8s 原始报错或命令 stderr。

| 语义分类 | HTTP | 错误码 | 说明与恢复动作 |
| --- | --- | --- | --- |
| 鉴权失败 | `401` | `UNAUTHORIZED` | 缺失/无效/撤销的 Sandbox Caller 凭据 |
| 能力越权 | `403` | `SANDBOX_CAPABILITY_FORBIDDEN` | 已认证 Caller 无权使用指定策略能力（非跨归属资源） |
| 不存在 / 跨归属 | `404` | `SANDBOX_NOT_FOUND` | 沙箱、三类键、Exec ID 不存在、已过期清理或属其他 Caller |
| 沙箱内路径不存在 | `404` | `SANDBOX_PATH_NOT_FOUND` | 存活沙箱内请求导出的目标路径不存在 |
| 参数非法 | `400` | `INVALID_ARGUMENT` | 未知 JSON 字段、非法键（含 `.` / `..`）、非法网络值、`AP_*` 保留 env、`waitMs` 越界等 |
| 媒体类型非法 | `415` | `UNSUPPORTED_MEDIA_TYPE` | 上传 `Content-Type` 与 `X-AP-Upload-Mode` 不匹配 |
| 日志偏移越界 | `416` | `SANDBOX_LOG_OFFSET_OUT_OF_RANGE` | `offset > totalBytes` |
| 幂等冲突 | `409` | `SANDBOX_IDEMPOTENCY_CONFLICT` | 同域同键使用不同规范指纹（含切换 `injectGateway`） |
| 单活动忙 | `409` | `SANDBOX_BUSY` | daemon 已有在途上传/导出/Exec；附 `Retry-After` 头，未占键可原键重试 |
| 同键上传进行中 | `409` | `SANDBOX_UPLOAD_IN_PROGRESS` | 同一 `uploadKey` 正在流式传输；调用方应只读 GET 观察 |
| 上传键已失败终结 | `409` | `SANDBOX_UPLOAD_KEY_FAILED` | 该 `uploadKey` 已记录确定发布前失败；修正后须换新键重试 |
| 上传目标已存在 | `409` | `SANDBOX_UPLOAD_TARGET_EXISTS` | `directory` 目标已存在或 `file` 目标为目录；不做合并覆盖 |
| 状态不允许 | `409` | `SANDBOX_INVALID_STATE` | 沙箱未处于 `ready` 时发起上传/导出/Exec |
| 写操作已封锁 | `409` | `SANDBOX_WRITE_FENCED` | 沙箱存在未收敛的 `starting`/`unknown` 操作；不阻塞 `DELETE` |
| 现场丢失 | `410` | `SANDBOX_LOST` | K8s 确认原 Pod 异常退出/消失（元数据仍可 GET） |
| 现场已终止 | `410` | `SANDBOX_TERMINATED` | 沙箱已删除、空闲回收或到截止期 |
| 内容不可用 | `410` | `SANDBOX_CONTENT_UNAVAILABLE` | 在线文件或日志随 `emptyDir` 消失（已确认回执仍可 GET） |
| 体积/条目超限 | `413` | `SANDBOX_PAYLOAD_TOO_LARGE` | 上传/导出体积、条目数、单文件或 Exec 请求体超限 |
| 模型未开放（A） | `422` | `SANDBOX_MODEL_CAPABILITY_DISABLED` | 切片 A 未开放模型能力时请求 `network: "gateway-only"`；绝不降级 `none` |
| 禁止网关注入 | `422` | `SANDBOX_INJECT_GATEWAY_DISALLOWED` | 在 `network: "none"` 沙箱请求 `injectGateway: true` |
| 永久超配额 | `422` | `SANDBOX_QUOTA_EXCEEDED` | 单请求永久超全局或该 Caller 有效上限，入队即拒 |
| 校验失败 | `422` | `SANDBOX_DIGEST_MISMATCH` / `SANDBOX_ARCHIVE_INVALID` / `SANDBOX_EXEC_CWD_MISSING` | 上传摘要不符、归档含越界链接或特殊文件、Exec `cwd` 缺失 |
| 上传超截止（已确认未发布） | `408` | `SANDBOX_UPLOAD_DEADLINE_EXCEEDED` | 对应 daemon 已确认未发布的 `408 UPLOAD_DEADLINE_EXCEEDED`；CP 落 `failed`（可查）、释放派发围栏、重试须换新键；未收到 daemon 确认回执仍走 `unknown` 不误判 |
| 单沙箱 Exec 达上限 | `422` | `SANDBOX_EXEC_LIMIT_REACHED` | 对应 daemon `EXEC_LIMIT_REACHED`（单沙箱已达 256 次 Exec 上限）；不保留 `opKey`，须新建沙箱 |
| 队列已满 | `429` | `SANDBOX_QUEUE_FULL` | 全局或该 Caller 排队槽已满；附 `Retry-After` 头（活跃满但队列有位时正常入队 `queued`） |
| 子系统未启用 | `503` | `SANDBOX_UNAVAILABLE` | CP 未启用 Sandbox 独立开关 |
| 结果不明 | `503` / `504` | `SANDBOX_OPERATION_UNKNOWN` | CP 派发后失联/超时，已置 `unknown` 并写封锁；禁盲目重放，用键 GET 观察 |
| *（切片 B 对比，A 不发射）* | `503` | `SANDBOX_GATEWAY_UNAVAILABLE` | *仅切片 B：已开启并配置模型能力但 `:8082` 网关不可达时发射，与 A 的 `422` 严格区分* |

---

## 3. 三类客户端操作键、确定性规范指纹与保留边界

### 3.1 键格式与承载位置

三类键格式统一为 `^[A-Za-z0-9._:-]{1,128}$` **且明确禁止单独的 `"."` 与 `".."`**（防止 URL 路径规约歧义，违规返 `400 INVALID_ARGUMENT`）。客户端须在发出写请求前生成并本地落盘键。

| 操作 | 写入口与键头 | 只读 GET 查回路径 | 作用域 |
| --- | --- | --- | --- |
| 创建 (`createKey`) | `POST /v1/sandboxes`，必填 `Idempotency-Key` | `GET /v1/sandbox/create-keys/{createKey}` | `(callerId, createKey)` |
| 上传 (`uploadKey`) | `POST /v1/sandboxes/{sandboxId}/uploads`，必填 `Idempotency-Key` | `GET /v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}` | `(callerId, sandboxId, uploadKey)` |
| 执行 (`opKey`) | `POST /v1/sandboxes/{sandboxId}/execs`，必填 `Idempotency-Key` | `GET /v1/sandboxes/{sandboxId}/exec-keys/{opKey}` | `(callerId, sandboxId, opKey)` |

### 3.2 确定性规范 JSON 指纹算法

`requestFingerprint` 统一定义为 `"sha256:" + lowerHex(SHA256(canonicalUTF8JSON))`。序列化规则：UTF-8 编码、对象键按 Unicode 码点升序排列、无多余空白、不做 HTML 转义、整数无小数/指数。**哈希前先补齐省略的默认值**，确保省略字段与显式传入默认值得到同一指纹：

- **`create` 规范对象**：`{idleTimeoutSeconds, labels, network, provisioningTimeoutSeconds, queueTimeoutSeconds, resourceProfile, template, ttlSeconds}`。
  - 省略 `labels` 规约为 `{}`（键升序）；省略 `network` 规约为 `"none"`；省略超时按生效默认值补齐；省略 `resourceProfile` 取模板默认档。
  - **旧快照重放规则**：`POST /v1/sandboxes` 必须先查 `(callerId, createKey)`。若旧记录已存在，比较来访请求时，省略的默认项以**旧记录保存的初始模板/默认快照**补齐，绝不因后续模板更新把原重放误判为冲突或产生新实例。
- **`upload` 规范对象**：`{contentSha256, mode, target}`。`contentSha256` 为小写 64 hex；`target` 去除尾斜杠（重复 `//`、`..` 直接 `400` 拒绝）。
- **`exec` 规范对象**：`{argv, cwd, env, injectGateway, stdinSha256, timeoutSeconds}`。
  - 省略 `cwd` 规约为沙箱 `templateSnapshot.defaultWorkdir`；省略 `env` 规约为 `{}`（键升序）；省略或空 `stdinBase64` 的 `stdinSha256` 规约为空字节 SHA-256（`e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`）；省略 `timeoutSeconds` 为 `300`；省略 `injectGateway` 为 `false`。观察参数（如 `waitMs`）不参与指纹。

### 3.3 幂等、只读观察与保留窗口

- **只读 GET 不触发副作用**：三类 `create-keys` / `upload-keys` / `exec-keys` GET 均只读取 CP 持久状态（不创建、不派发、不重传、不重输 `stdin`、不续期 `idleTimeout`、不访问 Registry）。`starting`/`unknown` 操作由 **CP 后台协调器独立向原 K8s 核验的 Pod UID 收敛**，不依赖调用方轮询 GET。
- **跨沙箱复用**：`uploadKey` 与 `opKey` 绑定 `sandboxId`，同 Caller 可在不同沙箱独立复用；定位沙箱必须先查 `createKey`，不得凭裸操作键猜沙箱。
- **保留与过期**：活动沙箱及任何未确认清理义务（Pod / Secret）**永不过期**。进入终态且清理全部确认后设置 `retentionExpiresAt = cleanedAt + 24h`：窗口内元数据与已确认回执仍可 GET，在线文件/日志不可用（`contentAvailable: false`，导出/日志返 `410 SANDBOX_CONTENT_UNAVAILABLE`）。过 24h 物理清理后 GET 返回 `404 SANDBOX_NOT_FOUND`（无永久墓碑，旧 `createKey` 再 POST 可能被视为全新创建）。**客户端绝不得把 `404`、过期或 `unknown` 当作“从未执行可自动重放”的证明**；确认重做实验须生成新键。

---

## 4. 切片 A 限额、超时与默认值总表

| 类别 | 参数 | 默认值 | 允许范围 / 硬上限 | 说明 |
| --- | --- | --- | --- | --- |
| 生命周期 | `queueTimeoutSeconds` | `300` s | `10` – `600` s | 仅 `queued` 阶段计时 |
| 生命周期 | `provisioningTimeoutSeconds` | `120` s | `30` – `300` s | 受 `min(now + provisioningTimeout, deadlineAt)` 约束 |
| 生命周期 | `idleTimeoutSeconds` | `300` s | `30` – `1800` s | 仅无活动时计时；只读 GET 不续期；daemon 原子封锁 |
| 生命周期 | `ttlSeconds` | `1800` s | `60` – `7200` s | 出队固化 `deadlineAt = dequeuedAt + ttlSeconds` |
| 生命周期 | K8s `activeDeadlineSeconds` | `ceil(deadlineAt-now)+60` s | 兜底防线 | 相对 `Pod.Status.StartTime` |
| 生命周期 | 终态元数据保留期 | `24` h | 清理确认后计时 | 活动与未清理义务永不过期 |
| 列表 | `limit` | `20` | `1` – `100` | 先按 `callerId` 过滤再分页 |
| 上传（目录） | 压缩体 / 展开体 / 传输超时 | — | `128 MiB` / `512 MiB` / `300` s | `application/gzip`，空闲读超时 `30s` |
| 上传（目录） | 条目 / 单文件 / 路径 / 深度 | — | `20,000` / `128 MiB` / `1024 B` / `64` | 拒绝越界链接与特殊文件 |
| 上传（单文件） | 体积 / 传输超时 | — | `128 MiB` / `120` s | `application/octet-stream`，空闲读超时 `30s` |
| 导出 | 路径数 / 排除项数 / 超时 | — | `64` / `32` / `300` s | 相对 `/work` 路径；空闲写超时 `30s` |
| 导出 | 展开体 / 压缩流 / 单文件 / 条目 | — | `512 MiB` / `256 MiB` / `128 MiB` / `20,000` | `multipart/mixed` + 末尾 `manifest` + `--<boundary>--` |
| Exec | `argv` / `env` / `stdinBase64` | — | `256` 项(`64 KiB`) / `64` 项(`32 KiB`) / `1 MiB`(解码) | JSON 上限 `2 MiB`；`env` 禁 `AP_*` |
| Exec | `timeoutSeconds` / `kill.gracePeriodSeconds` | `300` s / `2` s | `1` – `3600` s / `0` – `10` s | 受 `sandbox.deadlineAt` 截断 |
| Exec | `waitMs`（仅 `GET /execs/{execId}`） | `0` ms | `0` – `30000` ms | 单请求截止，**不改全局 `WriteTimeout`** |
| Exec | 单沙箱最大 Exec 数 | — | `256` | 防内存与磁盘无界增长 |
| 收敛窗口 | 未知状态后台收敛上限 | `30` s | Exec 断连后 `30s`；上传最迟 `min(sandbox.deadlineAt, uploadDeadlineAt + 30s)` | 断流立即核对，有证据立即结束；不缩短 `receiving` 传输窗；`sandbox.deadlineAt` 优先 |
| 日志预算 | `/run/ap-daemon` 卷 / 总日志 / 单流 / 单片 | — | `256 MiB`（`64 MiB` 预留） / `192 MiB` 总预算 / `16 MiB` 单流 / `4 MiB` 单片（默认 `1 MiB`） | 任一上限耗尽仍持续排空管道并置 `truncated: true` |

---

## A3 能力发现、固定模板与沙箱生命周期

> **移交归属**：随 **A3（[#579](https://github.com/lorelum/agent-platform/issues/579)）** 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`，同 PR 删除本节字段定义改链正式 OpenAPI。固定模板 `@sha256` digest 由 CP 启动配置钉死，**受理与查询零 Registry 访问**；`GET /v1/sandboxes/{sandboxId}` 与 `GET /v1/sandbox/create-keys/{createKey}` **即时返回，不声明 `waitMs`**。

### A3.1 `GET /v1/sandbox/capabilities`

```json
{
  "contractVersion": "v1",
  "callerId": "caller-bench-a",
  "modelCapabilityEnabled": false,
  "allowedNetworks": ["none"],
  "resourceProfiles": [
    {
      "name": "standard",
      "cpuMillis": 2000,
      "memoryMiB": 4096,
      "ephemeralStorageMiB": 4096,
      "workVolumeMiB": 4096,
      "daemonStateMiB": 256
    }
  ],
  "quotas": {
    "callerMaxActive": 4,
    "callerMaxQueued": 16,
    "globalMaxActive": 8,
    "globalMaxQueued": 32
  },
  "limits": {
    "queueTimeoutSeconds": { "default": 300, "min": 10, "max": 600 },
    "provisioningTimeoutSeconds": { "default": 120, "min": 30, "max": 300 },
    "idleTimeoutSeconds": { "default": 300, "min": 30, "max": 1800 },
    "ttlSeconds": { "default": 1800, "min": 60, "max": 7200 },
    "retentionHours": 24,
    "uploadDirCompressedMaxBytes": 134217728,
    "uploadDirUncompressedMaxBytes": 536870912,
    "uploadFileMaxBytes": 134217728,
    "exportUncompressedMaxBytes": 536870912,
    "execStdinMaxBytes": 1048576,
    "execWaitMaxMs": 30000,
    "logTotalRetainedMaxBytes": 201326592,
    "logStreamRetainedMaxBytes": 16777216,
    "logSliceMaxBytes": 4194304
  }
}
```

### A3.2 `GET /v1/sandbox/templates` 与 `GET /v1/sandbox/templates/{name}`

列出（`{ "items": [ SandboxTemplate ] }`）或查询当前 Caller 可用的固定模板（零 Registry 请求；未授权或不存在单查统一 `404 SANDBOX_NOT_FOUND`）：

```json
{
  "name": "ubuntu-node-offline",
  "platform": "linux/amd64",
  "imageDigest": "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
  "daemonImageDigest": "registry.example.internal/ap/sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
  "uid": 1000,
  "gid": 1000,
  "defaultWorkdir": "/work/workspace",
  "defaultNetwork": "none",
  "resourceProfile": "standard",
  "defaultEnv": {
    "LANG": "C.UTF-8"
  }
}
```

### A3.3 `POST /v1/sandboxes`

必填头 `Idempotency-Key: <createKey>`；请求体（`additionalProperties: false`，仅 `template` 必填，其余可选取默认；`labels` 最多 8 项，键 `^[a-z0-9._-]{1,32}$`，值 ≤ 64 B）：

```json
{
  "template": "ubuntu-node-offline",
  "resourceProfile": "standard",
  "network": "none",
  "queueTimeoutSeconds": 300,
  "provisioningTimeoutSeconds": 120,
  "idleTimeoutSeconds": 300,
  "ttlSeconds": 1800,
  "labels": {
    "case": "smoke-01"
  }
}
```

- 首次入队返回 **`202 Accepted`**（附 `Location: /v1/sandboxes/{sandboxId}`）与 `Sandbox` 视图；同键同规范指纹重放返回 **`200 OK`** 原 `Sandbox`；同键异参 `409 SANDBOX_IDEMPOTENCY_CONFLICT`；活跃已满但队列有位时正常入队 `queued`，仅当队列满返 `429 SANDBOX_QUEUE_FULL`（附 `Retry-After`）；永久超配额返 `422 SANDBOX_QUOTA_EXCEEDED`；`network: "gateway-only"` 返 `422 SANDBOX_MODEL_CAPABILITY_DISABLED`。

### A3.4 `Sandbox` 视图、查回、列表与 `DELETE`

```json
{
  "id": "11111111-1111-4111-8111-111111111111",
  "createKey": "create-20261224-001",
  "state": "ready",
  "terminationReason": null,
  "writeFenced": false,
  "network": "none",
  "resourceProfile": "standard",
  "templateSnapshot": {
    "name": "ubuntu-node-offline",
    "platform": "linux/amd64",
    "imageDigest": "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
    "daemonImageDigest": "registry.example.internal/ap/sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
    "uid": 1000,
    "gid": 1000,
    "defaultWorkdir": "/work/workspace",
    "cpuMillis": 2000,
    "memoryMiB": 4096,
    "ephemeralStorageMiB": 4096,
    "workVolumeMiB": 4096
  },
  "labels": {
    "case": "smoke-01"
  },
  "podUid": "22222222-2222-4222-8222-222222222222",
  "createdAt": "2026-12-24T12:00:00Z",
  "queueDeadlineAt": "2026-12-24T12:05:00Z",
  "dequeuedAt": "2026-12-24T12:00:01Z",
  "readyAt": "2026-12-24T12:00:06Z",
  "deadlineAt": "2026-12-24T12:30:01Z",
  "idleTimeoutSeconds": 300,
  "cancelRequestedAt": null,
  "terminatedAt": null,
  "retentionExpiresAt": null,
  "contentAvailable": true
}
```

- `state`：`queued` / `provisioning` / `ready` / `terminating` / `terminated` / `cancelled`。`queued` 时 `dequeuedAt`、`readyAt`、`deadlineAt`、`podUid` 为 `null`；Pod IP 永不暴露。
- `terminationReason`（首次落定永不覆盖）：`null` / `cancelled_in_queue` / `queue_timeout` / `provisioning_failed` / `provisioning_timeout` / `cancelled_during_provisioning` / `deleted_by_caller` / `idle_timeout` / `deadline_exceeded` / `pod_lost` / `oom_killed` / `daemon_unhealthy` / `write_fence_timeout`。
- **`GET /v1/sandbox/create-keys/{createKey}`**：即时返回 `200 OK` `{ "createKey": "...", "requestFingerprint": "sha256:...", "sandbox": <A3.4 Sandbox> }` 或 `404 SANDBOX_NOT_FOUND`。
- **`GET /v1/sandboxes/{sandboxId}`**：即时返回 `200 OK` `Sandbox` 或 `404 SANDBOX_NOT_FOUND`。
- **`GET /v1/sandboxes?state=...&limit=20&cursor=...`**：按 `callerId` 先过滤再分页，返回 `{ "items": [ Sandbox ], "nextCursor": null }`。
- **`DELETE /v1/sandboxes/{sandboxId}`**：幂等取消/销毁，**绝不被 `writeFenced` 或未知的上传/Exec 阻塞**。`queued` → `200 OK`（`cancelled`）；`provisioning`/`ready`/已 `terminating` → `202 Accepted`（`terminating`，区分“已请求删除”与“已回收”）；已 `terminated`/`cancelled` → `200 OK`（保留原 `terminationReason`）。

---

## A4 流式原子上传、上传键查回与稳定导出

> **移交归属**：随 **A4** 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`，同 PR 删除本节字段定义改链正式 OpenAPI。

### A4.1 `POST /v1/sandboxes/{sandboxId}/uploads` 与统一状态机

必填头：`Idempotency-Key: <uploadKey>`、`X-AP-Upload-Mode`（`directory` / `file`）、`X-AP-Upload-Target`（规范绝对路径：`directory` 限 `/work/workspace` 或 `/work/inputs/<subpath>`；`file` **仅允许** `/work/workspace/<subpath>` 或 `/work/inputs/<subpath>` 子路径，禁止直接指向 `/work/workspace` 或 `/work/inputs` 根，违规返 `400 INVALID_ARGUMENT`）、`X-AP-Content-SHA256`（小写 64 hex）、`Content-Type`（`application/gzip` 或 `application/octet-stream`）。请求体为原始流，CP 不落盘文件字节。

**CP 受理、写封锁与重试规则（派发围栏先于 I/O）**：

| 当前状态 / 事件 | CP 持久化与锁动作 | HTTP 响应与重试键规则 |
| --- | --- | --- |
| 归属不符或不存在 | 零写入 | `404 SANDBOX_NOT_FOUND`（优先于其他检查） |
| 已有同键异指纹 | 零写入 | `409 SANDBOX_IDEMPOTENCY_CONFLICT` |
| 已有同键同指纹 `committed` | 零写入（优先于目标存在检查） | `200 OK` 原 `UploadReceipt`，不重传不重扫目录 |
| 已有同键同指纹 `starting` | 零写入 | `409 SANDBOX_UPLOAD_IN_PROGRESS`（调用方用 GET 观察） |
| 已有同键同指纹 `unknown` | 保持 `writeFenced: true` | `409 SANDBOX_WRITE_FENCED`（等后台收敛，禁盲目重传） |
| 已有同键同指纹 `failed` | 保持 `failed` | `409 SANDBOX_UPLOAD_KEY_FAILED`（修正后**须换新 `uploadKey`**） |
| 派发前拒（非 `ready`、`writeFenced`、已有在途派发、`400`/`415`）或 daemon 明确拒 `409 BUSY` | **回滚占位与派发围栏、不保留该键、不置 `writeFenced`** | 返对应 `409`（`SANDBOX_BUSY`/`SANDBOX_WRITE_FENCED`/`SANDBOX_INVALID_STATE`）/`400`/`415`；调用方可**保留原 `uploadKey` 重试** |
| 新上传进入派发 | 短事务先原子抢占沙箱派发围栏（`!writeFenced` 且无在途派发）、写入 `status: "starting"` 并冻结 `uploadDeadlineAt = min(startedAt + 传输上限, sandbox.deadlineAt)`（`300s`/`120s`），**先于任何流式 I/O** | 携带必填头 `X-AP-Upload-Deadline` 流式转发至 K8s 核验后的原 Pod UID |
| daemon 确认原子提交（`201`） | CP 写入 `committed` 与回执元数据并释放派发围栏 | `201 Created` `UploadReceipt` |
| daemon 返回确定发布前失败（目标已存在、上传超截止 `408 UPLOAD_DEADLINE_EXCEEDED`、摘要不符、归档非法、超限） | CP 保留该键并写入 `status: "failed"` + 公开 `errorCode`（`408` 映射为 `SANDBOX_UPLOAD_DEADLINE_EXCEEDED`），释放派发围栏 | 返对应 `408`/`409`/`413`/`422`；GET 可查 `failed`，重试**须换新键**；未收到 daemon 确认回执绝不按此分支误判，仍走下行 `unknown` |
| 传输断连、超时、或 CP 落 `committed` 回执写库失败/崩溃 | 保留未清派发记录为 `starting`/`unknown` 并置 `sandbox.writeFenced = true` | 返 `503`/`504 SANDBOX_OPERATION_UNKNOWN`；**由 CP 后台独立收敛**，不阻塞 `DELETE` |

**上传后台收敛规则（最迟 `min(sandbox.deadlineAt, uploadDeadlineAt + 30s)`，`sandbox.deadlineAt` 优先）**：
- 发生断流、超时或 CP 恢复时，CP 后台协调器**立即**按原 K8s 核验 Pod UID 查询 daemon `GET /v1/uploads/{uploadKey}`，有确证即刻收敛，不因早期断连缩短 `receiving` 传输窗：
  - 返回 `committed` → CP 立即补写 `committed`（同时修复 CP 写库失败场景）并解除 `writeFenced`。
  - 返回 `failed` → CP 立即写 `failed` 并解除 `writeFenced`。
  - 返回 `receiving` 且未过 `uploadDeadlineAt` → 继续等待直至完成、失败或过 `uploadDeadlineAt`。
  - 返回 `404` → 调 `POST /v1/uploads/{uploadKey}/fence-absent` 原子核验：若返回 `{ existed: false, fenced: true }`，记 `failed`（`UPLOAD_NOT_RECEIVED`）并解除 `writeFenced`；若返回 `{ existed: true, upload: ... }`，按其实际 `upload.status`（`committed`/`failed`/`receiving`）对应上述分支处理。
  - 若 K8s 确认原 Pod 终止/消失 → 保留已证实终态或标 `unknown`，沙箱按 [daemon 协议 §4.3](../daemon/v1/protocol.md#43-无条件停止本地绝对截止与终结归因) 归因终结。
  - 若至最迟期限 **`min(sandbox.deadlineAt, uploadDeadlineAt + 30s)`** 仍无法证实 → 保持 `status: "unknown"`、**绝不解封、绝不覆盖目标**；若先达 `sandbox.deadlineAt` 则归因 `deadline_exceeded`，否则以 `write_fence_timeout` 转入回收。

**`UploadReceipt` 结构**：

```json
{
  "sandboxId": "11111111-1111-4111-8111-111111111111",
  "uploadKey": "up-001",
  "requestFingerprint": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
  "mode": "directory",
  "target": "/work/workspace",
  "contentSha256": "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "status": "committed",
  "source": "sandbox",
  "compressedBytes": 4096,
  "uncompressedBytes": 16384,
  "entryCount": 2,
  "committedAt": "2026-12-24T12:01:00Z",
  "errorCode": null,
  "contentAvailable": true
}
```

`status`：`starting` / `committed` / `failed` / `unknown`。`starting` 或 `failed` 时 `committedAt` 为 `null`、`source` 在 CP 侧未知/未达 daemon 时可为 `null`。

### A4.2 `GET /v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}`

纯只读观察（即时返回，无 `waitMs`，不触发派发，不续期 `idleTimeout`），返回 `200 OK` `UploadReceipt`（可如实观察 `starting` / `committed` / `failed` / `unknown` 及 `errorCode`）或 `404 SANDBOX_NOT_FOUND`。沙箱终结后 24h 内仍可读取原回执，`contentAvailable` 为 `false`。

### A4.3 `POST /v1/sandboxes/{sandboxId}/exports`

请求体（`additionalProperties: false`）：

```json
{
  "paths": ["workspace/out", "outputs/summary.json"],
  "exclude": ["node_modules", "workspace/out/tmp"],
  "format": "tar+gzip"
}
```

- `paths` 与 `exclude` 均为**相对 `/work` 的规范路径**（禁前导 `/`、禁 `.`/`..`，`paths` 首段限 `workspace`/`outputs`/`inputs`；`exclude` 含 `/` 按精确前缀、无 `/` 按单段匹配并剪枝目录）。
- 响应 `200 OK`：`Content-Type: multipart/mixed; boundary=<boundary>`、`X-AP-Export-Format: multipart-tar-gzip-v1`、`X-AP-Source: sandbox`、`Cache-Control: no-store`。
  - **Part 1 (`archive`)**：`application/gzip`，成员路径全为相对 `/work` 规范路径；
  - **Part 2 (`manifest`)**：`application/json`（结构见 [daemon 协议 §6.2](../daemon/v1/protocol.md#post-v1exports)，含 `complete: true`、`archiveSha256`、`archiveBytes`、`uncompressedBytes`、`entryCount`、`entries[]` 覆盖 `directory`/`file`/`symlink`），并以 `--<boundary>--` 完整结束。
- **客户端强制核验判据**：（1）流式将 Part 1 写临时文件并算 SHA-256 与字节数；（2）读完 Part 2 及结束分隔符 `--<boundary>--`，确认 `manifest.complete === true`、`archiveSha256`、`archiveBytes` 与 `entryCount === entries.length` 一致；（3）解包/查验时逐项检查 tar 成员无前导 `/`、无 `..`、无重名、符号链接不越界，且与 `manifest.entries[]`（路径、类型、权限、大小、文件 `sha256`、链接 `linkTarget`）一一匹配；（4）**绝不把 HTTP `200`、EOF 或 `Content-Length` 当作完整交付**，任何核验或写盘失败须删临时文件、**严禁调用 `DELETE`** 并在期限内重试导出。

---

## A5 Exec 同步受理、操作键查回、有界等待与日志流

> **移交归属**：随 **A5** 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`，同 PR 删除本节字段定义改链正式 OpenAPI。Exec **不是持久化命令队列**；CP 不保存原始 `stdin`、敏感 `env` 与完整命令正文；`waitMs` 仅用单请求截止，**不改全局 `WriteTimeout`**。

### A5.1 `POST /v1/sandboxes/{sandboxId}/execs`

必填头 `Idempotency-Key: <opKey>`；请求体（`additionalProperties: false`，上限 `2 MiB`）：

```json
{
  "argv": ["sh", "-c", "cat /work/inputs/task.txt && echo done"],
  "cwd": "/work/workspace",
  "env": {
    "CI": "1"
  },
  "stdinBase64": "",
  "timeoutSeconds": 300,
  "injectGateway": false
}
```

- **执行与受理流程**：
  1. 先校归属（`404` 优先），再查 `(callerId, sandboxId, opKey)`：同指纹返回 `200 OK` 原 `ExecView`（不双启）；异指纹返 `409 SANDBOX_IDEMPOTENCY_CONFLICT`（含仅切换 `injectGateway`）。
  2. 校 `sandbox.state == "ready"`、`!sandbox.writeFenced`、`injectGateway == false`（`true` 返 `422 SANDBOX_INJECT_GATEWAY_DISALLOWED`）。
  3. 短事务先原子抢占沙箱派发围栏（`!writeFenced` 且无在途派发；已有在途派发返 `409 SANDBOX_BUSY`、不留键）并落最小意图（`execId`、`opKey`、`requestFingerprint`、`cwd`、`timeoutSeconds`、`injectGateway`、`status: "starting"`），随后同步调 K8s 核验后的原 Pod UID daemon `POST /v1/execs`（`10s` 超时）。
  4. daemon 原子 claim + 启动后立即返回 `202`（不等 `stdin` 消费完；若 `execve` 失败则带终态 `status: "failed", errorCode: "EXEC_SPAWN_FAILED"`）：CP 用**单调条件更新**（`WHERE status = 'starting'`，防止迟到回执覆盖快速退出已落库的终态）推进状态并释放派发围栏，向调用方返回 **`202 Accepted`**（`Location: /v1/sandboxes/{sandboxId}/execs/{execId}`）与 `ExecView`。
  5. daemon 明确启动前拒绝：`409 BUSY` 回滚占位与派发围栏、返 `409 SANDBOX_BUSY`（不留键，可原键重试）；`422 EXEC_LIMIT_REACHED` 回滚占位与派发围栏、返 `422 SANDBOX_EXEC_LIMIT_REACHED`（不留键，须新建沙箱）；`422 EXEC_CWD_MISSING` 记 `not_started`、释放派发围栏、返 `422 SANDBOX_EXEC_CWD_MISSING`。
  6. 派发断连、超时或 CP 崩溃：保留 `starting`/`unknown`（**绝不冒充 `running`**）与 `sandbox.writeFenced = true`，返 `503`/`504 SANDBOX_OPERATION_UNKNOWN`（**不阻塞显式 `DELETE`**）。**CP 后台协调器**在 `30s` 收敛窗内向原 Pod UID 调 `POST /v1/execs/{execId}/fence-absent`：确认存在则同步真实状态并解除受理写封锁；确认 `existed: false, fenced: true` 方标 `not_started` 并解封；K8s 确认原 Pod 终止/消失则标 `lost`；超时仍无法证实则标 `unknown` 并以 `write_fence_timeout` 回收沙箱。**绝不在替身 Pod 重放。**

### A5.2 `ExecView`、查询、停止与日志

```json
{
  "execId": "33333333-3333-4333-8333-333333333333",
  "sandboxId": "11111111-1111-4111-8111-111111111111",
  "opKey": "run-01:step-1",
  "requestFingerprint": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
  "cwd": "/work/workspace",
  "timeoutSeconds": 300,
  "injectGateway": false,
  "status": "succeeded",
  "source": "sandbox",
  "exitCode": 0,
  "signal": null,
  "timedOut": false,
  "terminatedBy": null,
  "stdoutBytes": 128,
  "stdoutRetainedBytes": 128,
  "stdoutTruncated": false,
  "stderrBytes": 0,
  "stderrRetainedBytes": 0,
  "stderrTruncated": false,
  "reapClean": true,
  "createdAt": "2026-12-24T12:02:00Z",
  "startedAt": "2026-12-24T12:02:00Z",
  "finishedAt": "2026-12-24T12:02:03Z",
  "errorCode": null,
  "contentAvailable": true,
  "waitTimedOut": false
}
```

- `status`：`starting` / `running` / `succeeded` / `failed` / `timed_out` / `cancelled` / `not_started` / `unknown` / `lost`。`exitCode: 0` 标 `source: "sandbox"`，绝不等于评测通过；`waitTimedOut: true` 仅表本地等待超时，区别于 `timedOut: true`（远端命令超时）。
- **`GET /v1/sandboxes/{sandboxId}/execs/{execId}`**：可选 `waitMs`（`0..30000`，默认 `0`；越界 `400`）。断开本地 `GET` 绝不触发远端 `kill`；不续期 `idleTimeout`。
- **`GET /v1/sandboxes/{sandboxId}/exec-keys/{opKey}`**：即时只读观察（无 `waitMs`），不重输 `stdin`、不派发、不续期 `idleTimeout`。
- **`POST /v1/sandboxes/{sandboxId}/execs/{execId}/kill`**：可选 `{ "gracePeriodSeconds": 2 }`（`0..10`）。已终态返 `200 OK`，在途返 `202 Accepted`；仅杀该 Exec 进程组，不销毁沙箱（清场失败置 `unhealthy` 除外）。
- **`GET /v1/sandboxes/{sandboxId}/execs/{execId}/logs`**：必填 `stream=stdout|stderr`，可选 `offset`（默认 `0`）、`maxBytes`（默认 `1 MiB`，上限 `4 MiB`）。响应 `200 OK` `application/octet-stream`，透传 `X-AP-Stream`、`X-AP-Offset`、`X-AP-Next-Offset`、`X-AP-Total-Bytes`、`X-AP-Emitted-Bytes`、`X-AP-Truncated`、`X-AP-EOF`、`X-AP-Slice-SHA256`、`X-AP-Source: sandbox`。客户端须逐片校验 `X-AP-Slice-SHA256`，仅在 `X-AP-EOF: true` 且校验通过后确认读完。Pod 消失返 `410 SANDBOX_CONTENT_UNAVAILABLE`，偏移越界返 `416 SANDBOX_LOG_OFFSET_OUT_OF_RANGE`。
