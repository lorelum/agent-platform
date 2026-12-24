# AP Sandbox 公开 HTTP 暂存合同（切片 A · 无网现场）

> **暂存说明（零双份真源）**：本文档在切片 A1（[#577](https://github.com/lorelum/agent-platform/issues/577)）冻结切片 A 全部公开无网 HTTP 行为与字段定义，**不修改**现行 [control-plane.yaml](../../http/control-plane.yaml)。按 [契约导航](../README.md) 约定，A3/A4/A5 各自实现 Handler 时，必须在同一 PR 将对应章节移入 `contracts/http/control-plane.yaml`、生成 `web/src/api/types.ts`，并**删除本文对应字段定义段**，改链正式 OpenAPI。

- **适用范围**：仅离线能力（`network: "none"`）；拒绝模型能力与 `injectGateway: true`；不发布批次（`batchId`）、网关开关或私有镜像直传假路由。
- **关联合同**：内部传输与 daemon 语义见 [CP ↔ daemon 协议 v1](../daemon/v1/protocol.md)；正反例与故障收敛见 [切片 A 正反例](./slice-a-examples.md)；架构决策见 [ADR 0038](../../../docs/adr/0038-ephemeral-sandbox-domain.md)。

---

## 1. 认证、Caller 权限与存在性隐藏

### 1.1 专用认证边界

- 所有 `/v1/sandbox*` 与 `/v1/sandboxes*` 端点仅接受专用 Sandbox Caller Bearer：`Authorization: Bearer <sandbox-api-key>`。
- CP 管理 Token（`CONTROL_PLANE_TOKEN`）、本地用户浏览器会话 Cookie 与旧 Pi `ExecutionToken` 在此路由组均视为无效凭据，返回 **`401 UNAUTHORIZED`**。
- 当 CP 未启用 Sandbox 独立开关时，所有 Sandbox 路由统一返回 **`503 SANDBOX_UNAVAILABLE`**（不泄漏内部配置）。
- `callerId` 完全由服务端凭据映射决定（正则 `^[a-z0-9][a-z0-9._-]{0,63}$`），绝不取自请求体/请求头、token 原文或其 hash。轮换 API Key 保持同一 `callerId`，已有资源归属与幂等作用域不变。

### 1.2 `401` / `403` / `404` 边界

| HTTP 状态 | 适用条件 | 存在性保护要求 |
| --- | --- | --- |
| `401` | 缺失、格式错误、无效、已撤销或已禁用 Caller 的 Bearer 凭据 | 统一返回 `UNAUTHORIZED` |
| `403` | 已认证 Caller 无权使用某项全局/配置级能力（如无权使用指定 `resourceProfile` 或超出允许网络档的权限声明） | **严禁**用于任何带 `sandboxId`、`createKey`、`uploadKey`、`execId`、`opKey` 的跨归属访问 |
| `404` | 资源不存在、记录已过保留期物理清理、或资源归属其他 `callerId` | 跨 Caller 与不存在必须返回**完全相同的状态码、错误码与通用消息**（如 `SANDBOX_NOT_FOUND` / `"sandbox not found"`），不得通过错误文案或结构泄露他人资源存在性；列表接口先按 `callerId` 过滤再分页 |

---

## 2. 统一错误信封与错误码表

所有非 2xx JSON 错误沿用现行 CP OpenAPI 的 `ErrorResponse`（`contracts/http/control-plane.yaml`）：

```json
{
  "error": {
    "code": "SANDBOX_NOT_FOUND",
    "message": "sandbox not found",
    "status": 404,
    "traceId": "tr_01J0000000000000000000000"
  }
}
```

错误 `message` 必须脱敏，不得泄露 Pod IP、Secret 名称/值、K8s 原始报错、宿主路径或原始命令 stderr。

| 语义分类 | HTTP | 错误码 | 说明与恢复动作 |
| --- | --- | --- | --- |
| 鉴权失败 | `401` | `UNAUTHORIZED` | 缺失/无效/撤销的 Sandbox Caller 凭据 |
| 越权（非存在性） | `403` | `SANDBOX_CAPABILITY_FORBIDDEN` | 已认证 Caller 无权使用该模板/资源档等策略能力 |
| 不存在 / 跨归属 | `404` | `SANDBOX_NOT_FOUND` | 沙箱、创建键、上传键、Exec ID、操作键不存在、已过期或属其他 Caller |
| 沙箱内路径不存在 | `404` | `SANDBOX_PATH_NOT_FOUND` | 存活沙箱内请求导出的目标路径不存在（与沙箱不存在区分） |
| 参数非法 | `400` | `INVALID_ARGUMENT` | 未知 JSON 字段、非法键格式、非法网络枚举、`AP_*` 保留 env 键、`waitMs` 越界等 |
| 媒体类型非法 | `415` | `UNSUPPORTED_MEDIA_TYPE` | 上传 `Content-Type` 与 `X-AP-Upload-Mode` 不匹配 |
| 日志偏移越界 | `416` | `SANDBOX_LOG_OFFSET_OUT_OF_RANGE` | `offset > totalBytes` |
| 幂等冲突 | `409` | `SANDBOX_IDEMPOTENCY_CONFLICT` | 同域同键（`createKey`/`uploadKey`/`opKey`）使用不同规范参数（含切换 `injectGateway`） |
| 单活动忙 | `409` | `SANDBOX_BUSY` | daemon 已有在途上传、导出或 Exec；附 `Retry-After` 头，调用方稍后重试 |
| 上传目标已存在 | `409` | `SANDBOX_UPLOAD_TARGET_EXISTS` | `directory` 目标已存在/非空，或 `file` 目标为目录；不做合并覆盖 |
| 状态不允许 | `409` | `SANDBOX_INVALID_STATE` | 沙箱未处于 `ready`（如 `queued`/`provisioning`/`terminating`）时发起上传/导出/Exec |
| 写操作已封锁 | `409` | `SANDBOX_WRITE_FENCED` | 该沙箱存在未收敛的 `starting`/`unknown` 操作，拒绝新写操作直至收敛或回收 |
| 现场丢失 | `410` | `SANDBOX_LOST` | Pod 异常退出/失联/OOM 导致现场不可操作（元数据仍可 GET） |
| 现场已终止 | `410` | `SANDBOX_TERMINATED` | 沙箱已正常删除/空闲回收/到截止期，无法执行写/执行操作 |
| 内容不可用 | `410` | `SANDBOX_CONTENT_UNAVAILABLE` | 在线文件或日志随 `emptyDir` 消失不可读取（已确认回执元数据仍可 GET） |
| 体积/条目超限 | `413` | `SANDBOX_PAYLOAD_TOO_LARGE` | 上传压缩/展开体积、条目数、单文件或 Exec 请求体超限 |
| 能力未开放（切片 A） | `422` | `SANDBOX_MODEL_CAPABILITY_DISABLED` | 切片 A 未开放模型能力时请求 `network: "gateway-only"`；**严禁静默降级为 `none`** |
| 网关注入禁止 | `422` | `SANDBOX_INJECT_GATEWAY_DISALLOWED` | 在 `network: "none"` 沙箱上请求 `injectGateway: true` |
| 永久超配额 | `422` | `SANDBOX_QUOTA_EXCEEDED` | 单次请求永久超过全局或该 Caller 有效上限，入队即拒（重试无效） |
| 摘要/归档/路径校验失败 | `422` | `SANDBOX_DIGEST_MISMATCH` / `SANDBOX_ARCHIVE_INVALID` / `SANDBOX_EXEC_CWD_MISSING` | 上传 SHA-256 不符、归档含越界链接或特殊文件、Exec 工作目录不存在 |
| 队列满 / 槽位满 | `429` | `SANDBOX_QUEUE_FULL` / `SANDBOX_CAPACITY_FULL` | 瞬时排队/活跃上限已满；附 `Retry-After` 响应头 |
| 子系统未启用 | `503` | `SANDBOX_UNAVAILABLE` | CP 未启用 Sandbox 独立开关 |
| 操作结果不明 | `503` / `504` | `SANDBOX_OPERATION_UNKNOWN` | CP 派发上传或 Exec 后失联/超时，已落 `unknown` 并封锁新写；**禁止盲目重放**，请用键走只读 GET 核对 |
| *（切片 B 对比保留，A 不发射）* | `503` | `SANDBOX_GATEWAY_UNAVAILABLE` | *仅切片 B：已开启且配置了模型能力但 `:8082` 网关不可达时发射；用于与切片 A 的 `422 SANDBOX_MODEL_CAPABILITY_DISABLED` 严格区分* |

---

## 3. 三类客户端操作键、摘要规范与保留边界

### 3.1 键格式与承载位置

所有客户端操作键格式统一为 `^[A-Za-z0-9._:-]{1,128}$`（1–128 字节 URL 路径安全 ASCII，禁止空格、控制字符、`/`、`?`、`#`）。客户端在发送写请求**之前**生成并落盘保留键。

| 操作 | 写入口与键承载位置 | 只读 GET 查回路径 | 去重与查回作用域 | 规范请求指纹 `requestFingerprint`（`sha256:<64-hex>`） |
| --- | --- | --- | --- | --- |
| **创建** (`createKey`) | `POST /v1/sandboxes`，必填头 `Idempotency-Key` | `GET /v1/sandboxes/by-create-key/{createKey}` | `(callerId, createKey)` | 对规范化 JSON `{template, resourceProfile, network, queueTimeoutSeconds, provisioningTimeoutSeconds, idleTimeoutSeconds, ttlSeconds, labels(按键排序)}` 计算 SHA-256；**不按新模板重新解析旧请求** |
| **上传** (`uploadKey`) | `POST /v1/sandboxes/{sandboxId}/uploads`，必填头 `Idempotency-Key` | `GET /v1/sandboxes/{sandboxId}/uploads/by-key/{uploadKey}` | `(callerId, sandboxId, uploadKey)` | 对规范化 JSON `{mode, target(规范路径), contentSha256(小写64hex)}` 计算 SHA-256 |
| **执行** (`opKey`) | `POST /v1/sandboxes/{sandboxId}/execs`，必填头 `Idempotency-Key` | `GET /v1/sandboxes/{sandboxId}/execs/by-key/{opKey}` | `(callerId, sandboxId, opKey)` | 对规范化 JSON `{argv, cwd(规范路径), env(按键排序), stdinSha256(原始字节SHA-256), timeoutSeconds, injectGateway}` 计算 SHA-256；**不含 `waitMs` 等纯观察参数** |

### 3.2 幂等与只读查回不变量

1. **只读语义**：三类 `by-create-key` / `by-key` GET 均为纯只读查询，**不创建资源、不触发下发、不重传文件、不重输 `stdin`、不续期 `idleTimeout` 或保留期、不访问外部 Registry**。
2. **先查旧记录**：`POST /v1/sandboxes` 必须先查 `(callerId, createKey)` 再解析当前模板目录；`POST /uploads` 必须先查 `(callerId, sandboxId, uploadKey)` 再检查目标目录是否已存在。
3. **跨沙箱复用**：`uploadKey` 与 `opKey` 作用域绑定 `sandboxId`，同一 Caller 可以在不同沙箱中独立复用相同的 `uploadKey` 或 `opKey`；恢复 `sandboxId` 必须先凭 `createKey` 查回，绝不允许凭裸 `uploadKey`/`opKey` 猜测沙箱。
4. **同键异参**：同作用域内已存在记录但 `requestFingerprint` 不同，一律返回 **`409 SANDBOX_IDEMPOTENCY_CONFLICT`**（例如 `upload` 更换目标/模式/摘要，`exec` 仅切换 `injectGateway` 或修改 `argv`/`env`/`stdin`）。

### 3.3 保留窗口与过期边界

- **活动与未清理义务永不过期**：只要沙箱处于 `queued`/`provisioning`/`ready`/`terminating`，或仍存在未确认清理的 Pod / Secret（及后续切片的网关撤权待办），其记录与三类键**绝不因 TTL 被清理**。
- **终态重试窗口（`24h`）**：沙箱进入终态且所有外部清理义务确认完成后，设置 `retentionExpiresAt = cleanedAt + 24h`。窗口内：
  - `GET /v1/sandboxes/{id}` 与三类键 GET 均可读取原身份、请求指纹、终态原因及已确认的上传/执行回执；
  - 在线文件与日志已随 Pod 消失，`contentAvailable` 为 `false`，导出/日志流返回 `410 SANDBOX_CONTENT_UNAVAILABLE`。
- **物理清理后行为（无永久墓碑）**：超过 `retentionExpiresAt` 并经后台清理后，GET 返回 `404 SANDBOX_NOT_FOUND`（与从未存在、跨 Caller 同形）；服务端不维护永久墓碑，旧 `createKey` 再次 `POST` 可能被视为全新创建请求。**客户端绝不得将 `404`、过期或 `unknown` 当作“从未执行可自动重放”的证明**；若明确决定重新做实验，必须生成新键。

---

## 4. 切片 A 限额、超时与默认值总表

以下为切片 A 基准默认值与硬上限，实际生效配置由 `GET /v1/sandbox/capabilities` 向 Caller 如实披露：

| 类别 | 参数 | 默认值 | 允许范围 / 硬上限 | 说明 |
| --- | --- | --- | --- | --- |
| 生命周期 | `queueTimeoutSeconds` | `300` s | `10` – `600` s | 仅在 `queued` 阶段计时 |
| 生命周期 | `provisioningTimeoutSeconds` | `120` s | `30` – `300` s | 实际受 `min(now + provisioningTimeout, deadlineAt)` 约束 |
| 生命周期 | `idleTimeoutSeconds` | `300` s | `30` – `1800` s | 仅在无活动操作时计时；只读 GET 不续期；由 daemon 原子封锁 |
| 生命周期 | `ttlSeconds` | `1800` s | `60` – `7200` s | 出队时固化 `deadlineAt = dequeuedAt + ttlSeconds` |
| 生命周期 | K8s `activeDeadlineSeconds` | `ceil(deadlineAt-now)+60` s | 兜底防线 | 相对 `Pod.Status.StartTime`，仅覆盖 CP 与 daemon 同时失联 |
| 生命周期 | 终态元数据保留期 | `24` h | 清理完成后计时 | 活动及未清理义务永不过期 |
| 队列与并发 | 列表分页 `limit` | `20` | `1` – `100` | 先按 `callerId` 过滤再分页 |
| 上传（目录） | 压缩体 / 展开体 | — | `128 MiB` / `512 MiB` | `application/gzip`（tar.gz），流式校验 SHA-256 |
| 上传（目录） | 条目数 / 单文件 / 路径 / 深度 | — | `20,000` / `128 MiB` / `1024 B` / `64` | 拒绝越界链接及设备/FIFO/Socket |
| 上传（单文件） | 体积 / 传输超时 | — | `128 MiB` / `120` s | `application/octet-stream`，同目录暂存原子替换 |
| 上传（目录） | 传输超时 / 空闲读超时 | — | `300` s / `30` s | 同时受 `sandbox.deadlineAt` 约束 |
| 导出 | 路径数 / 排除项数 | — | `64` / `32` | 仅允许 `/work/{workspace,outputs,inputs}` |
| 导出 | 展开体 / 压缩流 / 单文件 / 条目 | — | `512 MiB` / `256 MiB` / `128 MiB` / `20,000` | `multipart/mixed` 流 + 末尾 `manifest` 校验 |
| 导出 | 传输超时 / 空闲写超时 | — | `300` s / `30` s | 持稳定导出锁期间禁止一切 Exec |
| Exec | `argv` / `env` / `stdinBase64` | — | `256` 项(`64 KiB`) / `64` 项(`32 KiB`) / `1 MiB`(解码后) | JSON 请求体上限 `2 MiB`；`env` 禁止 `AP_*` |
| Exec | `timeoutSeconds` | `300` s | `1` – `3600` s | 实际受 `sandbox.deadlineAt` 截断 |
| Exec | `waitMs`（仅 `GET /execs/{execId}`） | `0` ms | `0` – `30000` ms | 单请求有界等待，**不改全局 `WriteTimeout`** |
| Exec | `kill.gracePeriodSeconds` | `2` s | `0` – `10` s | SIGTERM → 宽限期 → SIGKILL + 进程组清场 |
| Exec | 单沙箱最大 Exec 数 | — | `256` | 防元数据与日志无界增长 |
| Exec | 写封锁收敛窗口 | `30` s | 固定上限 | `unknown` 超时未收敛则以 `write_fence_timeout` 回收沙箱 |
| 日志 | 每 Exec 持久化上限（stdout / stderr） | — | 各 `16 MiB` | 达上限置 `truncated: true` 并继续排空管道 |
| 日志 | 单次 `GET /logs` `maxBytes` | `1 MiB` | `1 B` – `4 MiB` | 带 `X-AP-Slice-SHA256` 切片校验 |

---

## A3 能力发现、固定模板与沙箱生命周期

> **移交归属**：本节随 **A3（[#579](https://github.com/lorelum/agent-platform/issues/579)）** Handler 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`；A3 PR 合入时删除本节字段定义，改链正式 OpenAPI。
>
> **A3 硬约束**：固定模板与 daemon `@sha256` digest 由 CP 启动配置钉死，**受理与查询零外部 Registry 访问**；`GET /v1/sandboxes/{sandboxId}` 与 `GET /v1/sandboxes/by-create-key/{createKey}` 均**即时返回，不声明 `waitMs`**。

### A3.1 `GET /v1/sandbox/capabilities`

返回当前认证 Caller 的生效能力与限额（无凭据、无其他 Caller 信息）。

- **响应 `200 OK`**：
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
      "logRetainedMaxBytes": 16777216,
      "logSliceMaxBytes": 4194304
    }
  }
  ```

### A3.2 `GET /v1/sandbox/templates` 与 `GET /v1/sandbox/templates/{name}`

列出或查询当前 Caller 可用的固定模板（全来自 CP 启动配置，不发 Registry 请求）。未授权或不存在模板在单查时统一返回 `404 SANDBOX_NOT_FOUND`。

- **`SandboxTemplate` 对象**：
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
- `GET /v1/sandbox/templates` 返回 `{ "items": [ SandboxTemplate, ... ] }`。

### A3.3 `POST /v1/sandboxes`

- **必填请求头**：`Idempotency-Key: <createKey>`
- **请求体**（`application/json`，`additionalProperties: false`）：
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
  仅 `template` 必填；其余可选取默认值。`labels` 最多 8 个键值对（键 `^[a-z0-9._-]{1,32}$`，值 ≤ 64 UTF-8 字节，禁止敏感凭据）。
- **状态码与语义**：
  - `202 Accepted`（首次受理入队，附 `Location: /v1/sandboxes/{sandboxId}`）
  - `200 OK`（同 `(callerId, createKey)` 同规范指纹重放，返回原 `Sandbox` 与原快照）
  - `400 INVALID_ARGUMENT`、`401 UNAUTHORIZED`、`403 SANDBOX_CAPABILITY_FORBIDDEN`、`404 SANDBOX_NOT_FOUND`（模板不存在或未授权给该 Caller）、`409 SANDBOX_IDEMPOTENCY_CONFLICT`、`422 SANDBOX_MODEL_CAPABILITY_DISABLED`（请求 `network: "gateway-only"`）、`422 SANDBOX_QUOTA_EXCEEDED`（永久超出配额上限）、`429 SANDBOX_QUEUE_FULL`（附 `Retry-After`）。

### A3.4 `Sandbox` 视图结构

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

- **`state` 枚举**：`queued` | `provisioning` | `ready` | `terminating` | `terminated` | `cancelled`（无悬空 `failed` 态）。
- **`terminationReason` 枚举**（首次落定后清理完成绝不覆盖）：`null` | `cancelled_in_queue` | `queue_timeout` | `provisioning_failed` | `provisioning_timeout` | `cancelled_during_provisioning` | `deleted_by_caller` | `idle_timeout` | `deadline_exceeded` | `pod_lost` | `oom_killed` | `daemon_unhealthy` | `write_fence_timeout`。
- 排队阶段（`queued`）时 `dequeuedAt`、`readyAt`、`deadlineAt`、`podUid` 均为 `null`，仅 `queueDeadlineAt` 有效；出队时才固化 `deadlineAt`。Pod IP 绝不暴露给调用方。

### A3.5 `GET /v1/sandboxes/by-create-key/{createKey}`

即时返回（无 `waitMs`）。命中返回 `200 OK`（`sandbox` 为完整的 A3.4 `Sandbox` 视图对象）：

```json
{
  "createKey": "create-20261224-001",
  "requestFingerprint": "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
  "sandbox": {
    "id": "11111111-1111-4111-8111-111111111111",
    "createKey": "create-20261224-001",
    "state": "queued",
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
    "podUid": null,
    "createdAt": "2026-12-24T12:00:00Z",
    "queueDeadlineAt": "2026-12-24T12:05:00Z",
    "dequeuedAt": null,
    "readyAt": null,
    "deadlineAt": null,
    "idleTimeoutSeconds": 300,
    "cancelRequestedAt": null,
    "terminatedAt": null,
    "retentionExpiresAt": null,
    "contentAvailable": false
  }
}
```

未命中、过 24h 清理期或属其他 Caller 统一返回 `404 SANDBOX_NOT_FOUND`。

### A3.6 `GET /v1/sandboxes/{sandboxId}` 与 `GET /v1/sandboxes`

- `GET /v1/sandboxes/{sandboxId}`：即时返回（无 `waitMs`）`200 OK` `Sandbox`；未命中或跨 Caller 统一 `404 SANDBOX_NOT_FOUND`。
- `GET /v1/sandboxes?state=...&limit=20&cursor=...`：仅返回当前 `callerId` 拥有的沙箱（按 `createdAt DESC, id DESC` 排序），先过滤归属再分页。响应 `200 OK`：`{ "items": [ Sandbox, ... ], "nextCursor": null }`。

### A3.7 `DELETE /v1/sandboxes/{sandboxId}`

幂等请求取消或销毁沙箱（跨 Caller 或不存在返回 `404 SANDBOX_NOT_FOUND`）：

- 原状态 `queued` → 转为 `cancelled`（`terminationReason: "cancelled_in_queue"`），返回 **`200 OK`** `Sandbox`。
- 原状态 `provisioning` / `ready` → 落停止意图并转 `terminating`（分别记 `cancelled_during_provisioning` / `deleted_by_caller`），返回 **`202 Accepted`** `Sandbox`（明确区分“已受理删除”与“已回收”）。
- 已处于 `terminating` → 幂等返回 `202 Accepted`（保留原 `terminationReason`）。
- 已处于 `terminated` / `cancelled` → 幂等返回 `200 OK`（保留原 `terminationReason`）。

---

## A4 流式原子上传、上传键查回与稳定导出

> **移交归属**：本节随 **A4** Handler 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`；A4 PR 合入时删除本节字段定义，改链正式 OpenAPI。

### A4.1 `POST /v1/sandboxes/{sandboxId}/uploads`

- **必填请求头**：
  - `Idempotency-Key: <uploadKey>`
  - `X-AP-Upload-Mode`: `directory` | `file`
  - `X-AP-Upload-Target`: 规范 POSIX 路径（`directory` 限 `/work/workspace` 或 `/work/inputs/...`；`file` 限 `/work/inputs/...` 或 `/work/workspace/...`）
  - `X-AP-Content-SHA256`: 原始请求体字节的小写 64 位 SHA-256
  - `Content-Type`: `application/gzip`（`directory`）或 `application/octet-stream`（`file`）
- **请求体**：原始二进制流（CP 透传流至 daemon，不在 CP 落盘文件字节）。
- **核心语义**：
  1. 先按 `(callerId, sandboxId, uploadKey)` 查已有记录（优先于目标存在检查）：同指纹且已 `committed` 直接返回 `200 OK` 原回执；异参返回 `409 SANDBOX_IDEMPOTENCY_CONFLICT`。
  2. 新上传在 SQLite 落最小意图（键、指纹、状态 `starting`）后流式发往原 Pod UID 的 daemon；daemon 持单活动锁校验、暂存 `/work/.staging`、比对 `X-AP-Content-SHA256` 并原子 `rename(2)` 发布后落持久回执。
  3. 确认成功后 CP 持久化回执元数据并返回 **`201 Created`** `UploadReceipt`；若派发后断连或超时，CP 记 `unknown` 并置沙箱 `writeFenced: true`，返回 `503`/`504 SANDBOX_OPERATION_UNKNOWN`。
- **`UploadReceipt` 结构**：
  ```json
  {
    "sandboxId": "11111111-1111-4111-8111-111111111111",
    "uploadKey": "up-001",
    "requestFingerprint": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
    "mode": "directory",
    "target": "/work/workspace",
    "contentSha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
    "status": "committed",
    "source": "sandbox",
    "compressedBytes": 4096,
    "uncompressedBytes": 16384,
    "entryCount": 12,
    "committedAt": "2026-12-24T12:01:00Z",
    "errorCode": null,
    "contentAvailable": true
  }
  ```
  `status` 枚举：`starting` | `committed` | `failed` | `unknown`。

### A4.2 `GET /v1/sandboxes/{sandboxId}/uploads/by-key/{uploadKey}`

即时返回（无 `waitMs`）`200 OK` `UploadReceipt`。未命中、已过期清理或跨 Caller 统一返回 `404 SANDBOX_NOT_FOUND`。
- 若 CP 记录为 `starting`/`unknown` 且沙箱仍在运行，CP 可向原 Pod UID 的 daemon 做只读核对并收敛状态；若 daemon 在原子发布与落回执间崩溃导致无法证实，保持 `status: "unknown"`，**绝不从当前工作目录反推结果，也不盲目覆盖**。
- 沙箱终止后在 24h 保留期内仍可读取原 `committed` 回执，但 `contentAvailable` 为 `false`。

### A4.3 `POST /v1/sandboxes/{sandboxId}/exports`

稳定导出工作区或输出目录（持 daemon 单活动锁期间禁止所有并发 Exec 与上传）。

- **请求体**（`application/json`，`additionalProperties: false`）：
  ```json
  {
    "paths": ["/work/workspace", "/work/outputs/report.json"],
    "exclude": ["node_modules"],
    "format": "tar+gzip"
  }
  ```
- **成功响应 `200 OK`**：
  - 响应头：`Content-Type: multipart/mixed; boundary=<boundary>`、`X-AP-Export-Format: multipart-tar-gzip-v1`、`X-AP-Source: sandbox`、`Cache-Control: no-store`。
  - **Part 1 (`archive`)**：`application/gzip` 规范 tar.gz 归档流。
  - **Part 2 (`manifest`)**：`application/json` 结束完成清单（字段与 [daemon 协议 §6.2](../daemon/v1/protocol.md#post-v1exports) 一致，含 `complete: true`、`archiveSha256`、`archiveBytes`、`uncompressedBytes`、`entryCount`、`entries[]`）。
- **客户端强制校验判据**：
  1. 必须将 Part 1 写至本地临时文件并同步计算 SHA-256 与字节数；
  2. 必须完整解析 Part 2，确认 `manifest.complete === true`；
  3. 必须核对本地计算的 Part 1 SHA-256 == `manifest.archiveSha256` 且字节数 == `manifest.archiveBytes`；解包时须逐项做路径 containment 检查（防越界符号链接/路径穿越）并核对每文件大小与 `sha256`；
  4. **绝不得将 HTTP `200`、连接正常 EOF 或 `Content-Length` 单独视作完整交付**。缺 Part 2、`complete !== true`、JSON 截断、摘要不符或本地落盘失败时，丢弃临时文件、**严禁调用 `DELETE /v1/sandboxes/{sandboxId}`**，在剩余期限内按原沙箱重试导出。
- **失败（未提交 `200` 前）**：`404 SANDBOX_NOT_FOUND`（沙箱不存在或跨 Caller）、`404 SANDBOX_PATH_NOT_FOUND`（路径不存在）、`409 SANDBOX_BUSY` / `SANDBOX_INVALID_STATE`、`410 SANDBOX_CONTENT_UNAVAILABLE` / `SANDBOX_LOST` / `SANDBOX_TERMINATED`、`413 SANDBOX_PAYLOAD_TOO_LARGE`、`422 SANDBOX_ARCHIVE_INVALID`。

---

## A5 Exec 同步受理、操作键查回、有界等待与日志流

> **移交归属**：本节随 **A5** Handler 合入 `contracts/http/control-plane.yaml` 并生成 `web/src/api/types.ts`；A5 PR 合入时删除本节字段定义，改链正式 OpenAPI。
>
> **A5 硬约束**：Exec **不是持久化命令队列**；CP 不持久化原始 `stdin`、敏感 `env` 与完整命令正文。`GET /v1/sandboxes/{sandboxId}/execs/{execId}?waitMs=...` 使用单请求上下文截止，**严禁修改主 HTTP Server 全局 `WriteTimeout`**。

### A5.1 `POST /v1/sandboxes/{sandboxId}/execs`

- **必填请求头**：`Idempotency-Key: <opKey>`
- **请求体**（`application/json`，`additionalProperties: false`，最大 `2 MiB`）：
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
  `argv` 必填且非空（1–256 项，总长 ≤ 64 KiB，无 NUL，原样 `execve` 不套 shell）；`cwd` 可选（默认模板 `defaultWorkdir`）；`env` 禁止 `AP_*` 前缀；`stdinBase64` 解码后 ≤ `1 MiB`；切片 A 中 `injectGateway: true` 返回 `422 SANDBOX_INJECT_GATEWAY_DISALLOWED`（但同 `opKey` 切换 `injectGateway` 先触发 `409 SANDBOX_IDEMPOTENCY_CONFLICT`）。
- **同步受理与状态不明收敛**：
  1. 先查 `(callerId, sandboxId, opKey)`：同指纹返回 `200 OK` 原 `ExecView`（绝不双启）；异参返回 `409 SANDBOX_IDEMPOTENCY_CONFLICT`。
  2. 检查 `sandbox.state == "ready"` 且 `!sandbox.writeFenced`。
  3. SQLite 落最小意图（`callerId`、`sandboxId`、`opKey`、`execId`、`requestFingerprint`、`cwd`、`timeoutSeconds`、`injectGateway`、`status: "starting"`），同步调用原 Pod UID daemon `POST /v1/execs`（`10s` 受理超时）。
  4. daemon 确认登记并返回 `202` 后，CP 落 `running` 并返回 **`202 Accepted`**（附 `Location: /v1/sandboxes/{sandboxId}/execs/{execId}`）与 `ExecView`。
  5. 若 daemon 明确拒绝启动（`409 BUSY`、`422 EXEC_CWD_MISSING` 等），CP 将该意图记为 `not_started`（不封锁沙箱）并返回对应错误。
  6. 若派发前/中 CP 崩溃、超时或失联：记录保持 `starting`/`unknown`（**绝不冒充 `running`**），CP 置 `sandbox.writeFenced = true` 封锁后续所有写操作并返回 `503`/`504 SANDBOX_OPERATION_UNKNOWN`；随后在 `30s` 收敛窗口内向原 Pod UID 核对（仅在 daemon `POST /v1/execs/{execId}/fence-absent` 返回 `{ existed: false, fenced: true }` 后方可确证 `not_started` 并解封；若 Pod 已失联则标 `lost`；超时仍无法确认则标 `unknown` 并将沙箱以 `write_fence_timeout` 转入回收）。**绝不在替代 Pod 上自动重放。**

### A5.2 `ExecView` 结构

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

- **`status` 枚举**：`starting` | `running` | `succeeded` | `failed` | `timed_out` | `cancelled` | `not_started` | `unknown` | `lost`。
- `exitCode: 0` / `status: "succeeded"` 仅代表现场进程退出 0 且清场干净（`source: "sandbox"`），**绝不代表评测或业务成功**。
- `waitTimedOut: true` 仅在携带 `waitMs > 0` 且本地等待窗口到期时命令仍非终态时为 `true`，明确区别于远端命令超时（`status: "timed_out"`, `timedOut: true`）。

### A5.3 `GET /v1/sandboxes/{sandboxId}/execs/{execId}`

- 查询参数：可选 `waitMs`（整数 `0..30000`，默认 `0`；越界返回 `400 INVALID_ARGUMENT`）。
- `waitMs > 0` 且 Exec 处于 `starting`/`running` 时，在单请求上下文截止内等待至终态或窗口到期后返回 `200 OK` `ExecView`；断开本地 `GET` 连接**绝不触发远端 `kill`**。
- 不续期 `idleTimeout`；未命中或跨 Caller 返回 `404 SANDBOX_NOT_FOUND`。

### A5.4 `GET /v1/sandboxes/{sandboxId}/execs/by-key/{opKey}`

即时只读查回（无 `waitMs`，与另外两类键查回保持一致）：返回 `200 OK` `ExecView`（含原 `execId` 与当前可知状态），无需重输 `stdin`、不触发派发、不续期 `idleTimeout`。未命中、过期清理或跨 Caller 返回 `404 SANDBOX_NOT_FOUND`。拿到 `execId` 后可再调 `GET /execs/{execId}?waitMs=...` 等待。

### A5.5 `POST /v1/sandboxes/{sandboxId}/execs/{execId}/kill`

请求体可选：`{ "gracePeriodSeconds": 2 }`（`0..10`，默认 `2`）。仅终止该 Exec 进程组，**不销毁沙箱**（除非清场失败导致 daemon 标 `unhealthy`）。
- 已终态幂等返回 `200 OK` `ExecView`；在途触发停止返回 `202 Accepted` `ExecView`；跨 Caller 或不存在返 `404 SANDBOX_NOT_FOUND`；沙箱已失联返 `410 SANDBOX_LOST`。

### A5.6 `GET /v1/sandboxes/{sandboxId}/execs/{execId}/logs`

- 查询参数：`stream=stdout|stderr`（必填）、`offset`（默认 `0`）、`maxBytes`（默认 `1048576`，上限 `4194304`）。
- 响应 `200 OK`：`Content-Type: application/octet-stream`，`Cache-Control: no-store`，透传 daemon 响应头：`X-AP-Stream`、`X-AP-Offset`、`X-AP-Next-Offset`、`X-AP-Total-Bytes`、`X-AP-Emitted-Bytes`、`X-AP-Truncated`、`X-AP-EOF`、`X-AP-Slice-SHA256`、`X-AP-Source: sandbox`。
- 客户端须按 `X-AP-Slice-SHA256` 校验每段原始字节，不能凭 HTTP `200` 或短读认定日志完整；仅当 `X-AP-EOF: true` 且流校验通过时方确认该流读取结束。
- Pod 消失后返回 `410 SANDBOX_CONTENT_UNAVAILABLE`；偏移越界返 `416 SANDBOX_LOG_OFFSET_OUT_OF_RANGE`；跨 Caller 或未知 Exec 返 `404 SANDBOX_NOT_FOUND`。不重置 `idleTimeout`。
