# AP Sandbox CP ↔ Daemon 内部协议 v1

本协议定义控制面与沙箱内 `ap-sandbox-daemon` 之间的私网控制与数据传输。身份与交付边界见 [ADR 0038](../../../../docs/adr/0038-ephemeral-sandbox-domain.md)。

- **调用方向**：严格单向 `CP → Sandbox Pod (:4701)`。调用方绝不直连 Pod；Pod 不回连 CP。
- **事实边界**：单容器同 UID 模型下，daemon 回报的所有命令结果、日志与文件清单均标 `source: "sandbox"`，不宣称防篡改审计。

---

## 1. 传输安全、实例 mTLS 与 K8s 身份核对

### 1.1 独立信任根（与 Worker Bridge 完全隔离）

Sandbox 使用独立于 [Worker Bridge v2](../../../worker-bridge/v2/protocol.md) 的两套自签名根 CA，分别存于 CP 侧受控 Secret，不共享私钥或权限：

| 证书角色 | 持有方 | 约束 |
| --- | --- | --- |
| **Sandbox Server Signing CA** (`server-ca.crt` / `server-ca.key`) | 仅 CP Secret | 建 Pod 前为不可复用 `sandboxId` 签发实例服务端叶证书；私钥永不进 Pod |
| **Sandbox Client CA** (`client-ca.crt`) + **CP Client Leaf** (`tls.crt` / `tls.key`) | CP Secret 持叶与私钥；仅公开 `client-ca.crt` 投影进 Pod | CP 拨号 daemon 的双向 TLS 身份；CP 客户端私钥永不进 Pod |

- **实例服务端叶证书**（建 Pod 前签发，**不预设 Pod IP 或 Pod UID**）：
  - `ExtKeyUsage`：仅 `ServerAuth`
  - 唯一 URI SAN：`spiffe://agent-platform/sandbox/instance/<sandboxId>`（小写 UUID）
  - DNS SAN：`<sandboxId>.sandbox.ap.internal`（合成 SNI，用于 TLS `ServerName` 主机名校验）
  - 有效期：`NotBefore = now - 2m`，`NotAfter = min(deadlineAt + 1h, now + 24h, serverCA.NotAfter)`
- **CP 客户端叶证书**：`ExtKeyUsage` 仅 `ClientAuth`，唯一 URI SAN `spiffe://agent-platform/sandbox/control-plane`。

### 1.2 监听、连接校验与重连规则（Fail-Closed）

- **监听**：daemon 仅在容器接口监听 HTTPS（TLS 1.3，HTTP/1.1）端口 **`4701`**，强制 `RequireAndVerifyClientCert`，验证证书链（仅信任挂载的 `client-ca.crt`）、有效期、显式 `ClientAuth` 及唯一 URI SAN `spiffe://agent-platform/sandbox/control-plane`。
- **CP 拨号与重启恢复**：
  - CP 持久化 `(sandboxId, podName, podUid)`，**不将缓存的 Pod IP 当作权威身份**。建连或 CP 重启恢复前，CP 先向受控 Kubernetes API 核对 `podName` 的当前 `metadata.uid == podUid` 与运行状态，取 K8s 最新观测到的 `status.podIP` 再拨号。
  - 拨号设置 TLS `ServerName = <sandboxId>.sandbox.ap.internal`，禁用跨实例连接复用，校验 Sandbox Server Signing CA 链、有效期、主机名、显式 `ServerAuth` 与唯一 URI SAN `spiffe://agent-platform/sandbox/instance/<sandboxId>`。
  - **daemon 失联不等于现场丢失**：网络超时或连接断开只表示当前不可达；仅当 K8s 确认原 `podUid` 已终止或消失时，CP 方可认定现场丢失（`pod_lost` / `lost`）。

---

## 2. 协议版本、每请求头与升级策略

daemon 启动时从 Downward API（`metadata.uid`）读取 `podUid`，从启动参数/环境变量读取不可变的 `sandboxId`、`deadlineAt`、`idleTimeoutSeconds` 并立即读入内存，**绝不透传至任何子进程环境**。

- **所有 CP → daemon 请求必带**：
  - `X-AP-Sandbox-Protocol: v1`
  - `X-AP-Sandbox-ID: <sandboxId>`
  - `X-AP-Pod-UID: <podUid>`
  - `X-AP-Trace-ID: <traceId>`（可选，1–64 ASCII 字符）
- **所有 daemon → CP 响应必回显**：`X-AP-Sandbox-Protocol: v1`、`X-AP-Sandbox-ID`、`X-AP-Pod-UID`。CP 收到响应后须二次校验三头与预期精确一致，不匹配绝不视为 `ready` 或成功。
- **校验优先级（先于任何状态或文件系统访问）**：
  - 缺少或不支持 `X-AP-Sandbox-Protocol` → `426 Upgrade Required`（`code: "PROTOCOL_VERSION_UNSUPPORTED"`，`details.supportedVersions: ["v1"]`）
  - `X-AP-Sandbox-ID` 不匹配 → `409 Conflict`（`code: "INSTANCE_MISMATCH"`）
  - `X-AP-Pod-UID` 不匹配 → `409 Conflict`（`code: "POD_UID_MISMATCH"`）
- **在途升级与版本配对策略**：禁止静默降级或协商。
  - `v1` 端点不兼容时先排空在途实例，再切换模板中的 daemon digest。通用路由错误 `404 NOT_FOUND` 不表示业务资源缺失。CP 仅按对应的 `UPLOAD_NOT_FOUND`、`PATH_NOT_FOUND` 或 `EXEC_NOT_FOUND` 处理缺失，避免误封锁或误结案。
  - 破坏性升级至 `v2` 仅允许二选一：（1）CP 同时兼容 `v1`（已固定 `v1` daemon digest 的在途沙箱）与 `v2`（新出队沙箱）；（2）停受理并排空所有在途 `v1` 沙箱后再升级 CP 与固定 daemon digest。

---

## 3. Pod 安全上下文、权限与布局约束

Pod 从只读 `ImageVolume` 直接启动 daemon，必须满足：

- `restartPolicy: Never`（单容器生命周期内 PID 1 退出即容器终结，不原地重启）；
- 独立 PID 命名空间，daemon 为 **PID 1**（负责回收孤儿进程）；
- Pod 级 `securityContext`：`runAsNonRoot: true`、`runAsUser: <uid>`、`runAsGroup: <gid>`、**`fsGroup: <gid>`**、`seccompProfile: RuntimeDefault`；容器级：`allowPrivilegeEscalation: false`、`capabilities.drop: ["ALL"]`、`readOnlyRootFilesystem: true`、`automountServiceAccountToken: false`、`enableServiceLinks: false`（init 同等受限）。
- **Secret 与卷可读可写性**：Kubernetes 投影 Secret 默认属主 `root:root`（`0:0`），`0400` 会导致非 root daemon 启动无法读取。因此实例 TLS Secret 必须配置 **`defaultMode: 0440`** + Pod 级 `fsGroup: <gid>` + **严格 `items` 白名单（仅投影 `tls.crt`、`tls.key`、`client-ca.crt`）**只读投影至 `/run/ap-tls/`（启动时一次性读入内存，不可读立即 fail-closed 退出）；实例级模型网关令牌仅保存在 Secret 独立键 `gateway-token` 中，**绝不投影到 Pod 卷**。同时 `fsGroup: <gid>` 保证非 root UID/GID 对 `/work`、`/work/.staging`、`/run/ap-daemon` 具备写权限，daemon 启动自检三处可写性与 `/work/workspace` 尚未存在，不通过即 fail-closed 退出。

| 挂载路径 | 类型与权限 | 用途 | 文件 API 可访问 |
| --- | --- | --- | --- |
| `/opt/ap` | 只读（唯一冻结布局） | `ap-sandbox-daemon` 二进制 | **严禁** |
| `/run/ap-tls` | 只读 Secret 投影（`0440` + `fsGroup`） | `tls.crt`、`tls.key`、`client-ca.crt` | **严禁** |
| `/run/ap-daemon` | 独立可写 `emptyDir`（`sizeLimit: 256 MiB`） | Exec 有界分流日志（总预算 `192 MiB`，预留 `64 MiB` 运行余量） | **严禁** |
| `/work` | 单一可写 `emptyDir`（含 `sizeLimit`） | 工作卷根与新模板默认工作目录（`defaultWorkdir` 省略时取 `/work`） | 仅限允许子根 |
| `/work/workspace` | 位于 `/work` 内，**默认不预建** | 首次目录上传原子 `rename(2)` 目标，及可显式指定的项目工作目录 | 上传 / 导出允许 |
| `/work/inputs` | 启动预建空目录 | 配置与只读输入 | 上传 / 导出允许 |
| `/work/outputs` | 启动预建空目录 | 工作负载输出 | 仅导出允许 |
| `/work/bin`、`/work/tools`、`/work/cache` | 启动预建空目录 | 用户态工具与缓存；默认 `PATH` 在系统目录末尾追加 `/work/bin:/work/tools/bin` | 上传 / 导出禁止 |
| `/work/.staging` | 启动预建空目录（同文件系统） | 上传暂存目录，保障原子 `rename(2)` | **严禁** |
| `/tmp`、`$HOME`（`/home/sandbox`） | 独立可写挂载 | 临时文件与家目录 | **严禁** |

- daemon 从 `/run/ap-daemon` 或 `/work` 启动，**绝不预建 `/work/workspace`**。所有路径解析拒绝 `..`、NUL、越界符号链接与特殊文件（设备/FIFO/Socket）。

---

## 4. 纯内存短锁状态机、单活动互斥与原子空闲封锁

### 4.1 单容器生命周期内存模型与短锁纪律

因 daemon 为 PID 1 且 `restartPolicy: Never`，任何 daemon 进程退出都等同容器终结、不会在同 Pod UID 内重启。因此 daemon 在**短互斥锁内只做纯内存状态转换**——**严禁在持锁期间执行任何磁盘 `fsync`、文件读写、`execve`、管道写入或网络 I/O**。

内存状态包括：
- `lifecycle`：`running` / `idle_fenced` / `stopping` / `deadline_expired` / `unhealthy`
- `activeOp`：`null` 或 `{ kind: "upload" | "export" | "exec", id, startedAt }`
- `idleSince`：单调时钟 + UTC 时间戳。初始化于 daemon 自检完成进入 `running` 时刻；仅在上传、归档导出或 Exec 释放活动槽时重置。所有 GET 均不重置，包括使用同一活动槽的单文件下载。
- 内存去重与围栏表：`uploads[uploadKey]`、`fencedUploads[uploadKey]`、`execs[execId]`、`fencedExecs[execId]`。

### 4.2 单活动登记与原子条件空闲封锁

**登记新活动（上传、稳定导出、Exec 共用）**：在短锁内原子检查：
1. `lifecycle != "running"` → 按当前状态返回 `409 IDLE_FENCED` / `409 STOPPING` / `409 DEADLINE_EXPIRED` / `500 DAEMON_UNHEALTHY`。
2. 当前单调/墙钟时间 `>= deadlineAt` → 原子切 `lifecycle = "deadline_expired"`，触发异步停机，返回 `409 DEADLINE_EXPIRED`。
3. `activeOp != null` → 返回 **`409 BUSY`**（不在 daemon 内排第二层队列）。
4. 写入 `activeOp` 并**立即释放锁**，随后在锁外执行 I/O 或进程管理。

**条件空闲封锁（`POST /v1/lifecycle/idle-fence` 与 daemon 本地空闲检测共享同一短锁判断）**：
1. 若 `lifecycle == "idle_fenced"` → 幂等返回 `200 OK` `{ "fenced": true, "reason": "idle_timeout", "fencedAt": "...", "idleSince": "..." }`。
2. 若已为 `deadline_expired` / `stopping` / `unhealthy` → 返回 `200 OK` 附实际 `reason`（`deadline_exceeded` / `explicit_stop` / `daemon_unhealthy`）。
3. 若 `activeOp != null` → **活动先赢**，返回 `409 BUSY`（统一错误信封，见 §5）。
4. 若 `now - idleSince < idleTimeout` → **未到空闲阈值**，返回 `409 NOT_IDLE`（统一错误信封）。
5. 否则（无活动且空闲已到）→ **空闲先赢**，原子置 `lifecycle = "idle_fenced"` 并记录 `fencedAt`，拒绝后续一切写/导出/执行操作，返回 `200 OK` `{ "fenced": true, "reason": "idle_timeout", "fencedAt": "...", "idleSince": "..." }`。

**关键守则**：
- **`idle_fenced` 保持存活可查询**：进入 `idle_fenced` 后 daemon **不自动退出**，继续响应 `GET /v1/status`、幂等 `POST /v1/lifecycle/idle-fence` 与只读回执/日志查询，直至 CP 发送显式 `POST /v1/lifecycle/stop`、K8s 删除 Pod，或到达 `deadlineAt`。
- **禁止绕开空闲封锁**：CP 仅在收到 `200 { fenced: true, reason: "idle_timeout" }`（或 `GET /v1/status` 观测到 `lifecycle: "idle_fenced"`）后，方可按 `idle_timeout` 进入回收。`409 BUSY`、`409 NOT_IDLE`、超时或失联绝不视为封锁成功。`POST /v1/lifecycle/stop` 携带 `reason: "reclaim_idle_fenced"` 时，若 daemon 尚未处于 `idle_fenced`，必须返回 `409 NOT_IDLE_FENCED`，防止未封锁直接停止绕开竞态保护。

### 4.3 无条件停止、本地绝对截止与终结归因

- **`POST /v1/lifecycle/stop`**（`reason` 为 `deleted_by_caller` / `deadline_exceeded` / `write_fence_timeout`）与**本地 `deadlineAt` 到期**均不受 `activeOp` 阻塞：
  - 短锁内切 `lifecycle`（`stopping` 或 `deadline_expired`）并关闭全局取消信号；锁外取消在途上传/导出（清理 `.staging`），对在途 Exec 发 `SIGTERM` → 宽限期 → `SIGKILL` 并回收进程组/孤儿，随后退出进程。
- **退出码约定**（供 CP 与 kubelet 终态联合归因）：
  - `0`：经 `POST /v1/lifecycle/stop` 优雅退出；
  - `124`：本地 `deadlineAt` 到期自停（CP 离线兜底；单调计时防墙钟回拨）；
  - 其他非零 / 信号 / `OOMKilled`：异常退出。
- **CP 终结归因优先级（严禁用恢复时墙钟覆盖先前事实）**：
  1. CP 已持久化的明确停止意图（如 `deleted_by_caller`、`cancelled_during_provisioning`、`idle_timeout`（仅确认封锁后）、`write_fence_timeout`）永不覆盖。
  2. 否则按 kubelet 容器终态判定：`Terminated.Reason == "OOMKilled"` → `oom_killed`；其次 `ExitCode == 124` 或 `Pod.Status.Reason == "DeadlineExceeded"` 或 `Terminated.FinishedAt >= deadlineAt` → `deadline_exceeded`；其次已观测 `unhealthy` → `daemon_unhealthy`；其余异常退出或 Pod 消失 → `pod_lost`。

---

## 5. 统一错误信封

所有非 2xx daemon JSON 响应严格使用同一结构（绝不混用顶层 `fenced` 等异构字段）：

```json
{
  "code": "BUSY",
  "message": "another operation is currently active",
  "details": {
    "activeOp": {
      "kind": "upload",
      "id": "up-001",
      "startedAt": "2026-12-24T12:00:01Z"
    },
    "idleSince": "2026-12-24T12:00:00Z"
  }
}
```

典型 `409` `details` 字段：
- `BUSY`：`activeOp`、`idleSince`
- `NOT_IDLE`：`idleSince`、`idleRemainingMs`
- `IDLE_FENCED`：`fencedAt`、`fenceReason`
- `NOT_IDLE_FENCED`：`lifecycle`
- `UPLOAD_CONFLICT` / `EXEC_CONFLICT` / `UPLOAD_TARGET_EXISTS` / `UPLOAD_FENCED` / `EXEC_FENCED` / `INSTANCE_MISMATCH` / `POD_UID_MISMATCH`：可选摘要（脱敏，不含凭据、原 `env` 或宿主敏感路径）。

---

## 6. 端点规范（`:4701/v1/*`）

| 职责 | 方法与路径 | 用途 | 是否重置 `idleSince` |
| --- | --- | --- | --- |
| 生命周期 | `GET /v1/ready` | 就绪握手、权限与布局核验 | 否 |
| 生命周期 | `GET /v1/status` | 查询生命周期、当前活动与封锁状态 | 否 |
| 生命周期 | `POST /v1/lifecycle/idle-fence` | 原子条件空闲封锁（幂等可查） | 否 |
| 生命周期 | `POST /v1/lifecycle/stop` | 显式停止并退出 | 否 |
| 文件 | `POST /v1/uploads/{uploadKey}` | 流式接收、校验摘要并原子提交 | 释放 `activeOp` 时重置 |
| 文件 | `GET /v1/uploads/{uploadKey}` | 只读查询内存上传状态与回执 | 否 |
| 文件 | `POST /v1/uploads/{uploadKey}/fence-absent` | 原子核验 `uploadKey` 是否存在；不存在则落内存拒绝围栏 | 否 |
| 文件 | `POST /v1/exports` | 占锁稳定导出（`multipart/mixed` 归档 + 末尾完成清单） | 释放 `activeOp` 时重置 |
| 文件 | `GET /v1/files?path=outputs/answer.md` | 互斥读取普通文件，先给出长度与摘要 | 否 |
| 命令 | `POST /v1/execs` | 同步受理（原子 claim + 锁外 spawn + 异步泵） | 释放 `activeOp` 时重置 |
| 命令 | `GET /v1/execs` | 内部只读批量快照（每沙箱至多 256 条元数据，不含输入/日志） | 否 |
| 命令 | `GET /v1/execs/{execId}` | 只读查询 Exec 状态（支持有界 `waitMs`） | 否 |
| 命令 | `POST /v1/execs/{execId}/fence-absent` | 原子核验 `execId` 是否存在；不存在则落内存拒绝围栏 | 否 |
| 命令 | `POST /v1/execs/{execId}/kill` | 终止在途 Exec 并回收进程组 | 否（由释放触发） |
| 命令 | `GET /v1/execs/{execId}/logs` | 按流与字节偏移读取持久化日志切片 | 否 |

### 6.1 生命周期端点

`GET /v1/ready` 的 `execMaxTimeoutSeconds` 是单轮预算上限（整数 3600..25200 秒），不是剩余时间。新版 daemon 声明 25200；仅缺字段的旧 v1 按 3600，显式 null、类型或范围错误拒绝就绪。CP 在原 Pod UID 校验通过的就绪转移中保存原值，不按当时部署值裁剪；升级前已就绪记录按 3600。仅新键受部署与原 daemon 较小上限约束。旧 CP 仍限 3600；先升级 CP 再登记新 daemon digest。沿用 `effectiveDeadlineAt = min(派发前当前时间 + timeoutSeconds, deadlineAt)`，不重新计时或延长现场。

- **`GET /v1/ready`**（CP 超时 `5s`）：daemon 启动自检时一次性确认 `/work/workspace` 尚未预建并记录 `workspacePreexisting: false`（后续上传或 Exec 创建 `/work/workspace` 后的重复 `/v1/ready` 探测**不得**判为布局错误）；每次探测均核验 `/work`、`/work/.staging`、`/run/ap-daemon` 可写且 `lifecycle == "running"`。B1/B2 通过 `network`（`none` / `gateway-only` / `internet` / `internet-gateway`，来自启动时读取并立即清除的 `AP_DAEMON_NETWORK`）与 `gatewayInjectionSupported`（仅当 `network` 为 `gateway-only` 或 `internet-gateway` 时为 `true`，声明本 daemon 支持按轮 mTLS 注入，**不声称已预加载令牌**）完成版本配对；缺此声明的旧 daemon 仅兼容 `none`，其余三种模式必须精确匹配 `network` 且 `gatewayInjectionSupported` 与预期一致，否则 CP 绝不将其发布为 `ready`。成功 `200 OK`：
  ```json
  {
    "protocolVersion": "v1",
    "sandboxId": "11111111-1111-4111-8111-111111111111",
    "podUid": "22222222-2222-4222-8222-222222222222",
    "daemonVersion": "0.1.0",
    "execMaxTimeoutSeconds": 25200,
    "lifecycle": "running",
    "deadlineAt": "2026-12-24T12:30:00Z",
    "idleTimeoutSeconds": 300,
    "idleSince": "2026-12-24T12:00:05Z",
    "serverTime": "2026-12-24T12:00:06Z",
    "workRoot": "/work",
    "workspacePreexisting": false,
    "activeOp": null,
    "network": "none",
    "gatewayInjectionSupported": false
  }
  ```
- **`GET /v1/status`**（CP 超时 `5s`）：返回 `{ lifecycle, activeOp, idleSince, fencedAt, fenceReason, deadlineAt, serverTime }`。
- **`POST /v1/lifecycle/idle-fence`**（CP 超时 `5s`）：见 §4.2；成功 `200 OK` 返回 `{ fenced: true, reason, fencedAt, idleSince }`；冲突返 `409 BUSY` 或 `409 NOT_IDLE`（§5 统一信封）。
- **`POST /v1/lifecycle/stop`**（CP 超时 `5s`）：请求 `{ "reason": "deleted_by_caller", "gracePeriodSeconds": 2 }`。`reason` 枚举：`deleted_by_caller` / `deadline_exceeded` / `write_fence_timeout`（无条件停止）或 `reclaim_idle_fenced`（要求当前已 `idle_fenced`，否则 `409 NOT_IDLE_FENCED`）。`gracePeriodSeconds` `0..10`（默认 `2`）。返回 `200 OK` `{ "accepted": true, "lifecycle": "stopping", "reason": "...", "stoppedAt": "..." }`。

### 6.2 流式原子上传、围栏与稳定导出

#### `POST /v1/uploads/{uploadKey}`

必填头：`X-AP-Upload-Mode`（`directory` / `file`）、`X-AP-Upload-Target`（规范绝对路径：`directory` 限 `/work/workspace` 或 `/work/inputs/<subpath>`；`file` **仅允许** `/work/workspace/<subpath>` 或 `/work/inputs/<subpath>` 子路径，禁止直接指向 `/work/workspace` 或 `/work/inputs` 根）、`X-AP-Content-SHA256`（小写 64 hex）、`X-AP-Upload-Deadline`（必填 RFC3339 时间戳，须 `<= sandbox.deadlineAt`）、`Content-Type`（`application/gzip` 或 `application/octet-stream`）。

1. **短锁内原子检查与占位（零 I/O）**：
   - 若 `fencedUploads[uploadKey]` 存在 → `409 UPLOAD_FENCED`。
   - 若 `uploads[uploadKey]` 存在：
     - 参数指纹不同 → `409 UPLOAD_CONFLICT`。
     - `status == "committed"` → `200 OK` 原回执（优先于目标存在检查，绝不重读工作目录）。
     - `status == "receiving"` → `409 UPLOAD_IN_PROGRESS`。
     - `status == "failed"` → 返回原确定失败错误码（如 `422 DIGEST_MISMATCH` / `409 UPLOAD_TARGET_EXISTS` / `408 UPLOAD_DEADLINE_EXCEEDED`）。
   - 检查 `lifecycle == "running"`、未过 `sandbox.deadlineAt`、且当前时间早于 `X-AP-Upload-Deadline`（迟到请求已过上传截止直接拒收 `408 UPLOAD_DEADLINE_EXCEEDED`，不发布）；检查 `activeOp == null`（忙则 `409 BUSY`，**不登记 `uploads[uploadKey]`**，允许调用方复用原键重试）。
   - 原子登记 `activeOp = { kind: "upload", id: uploadKey }` 与 `uploads[uploadKey] = { status: "receiving", uploadDeadlineAt, ... }`，**释放锁**。
2. **锁外流式处理与原子提交**：
   - 预检目标：`directory` 目标必须尚不存在（父目录须存在），否则清理并转 `failed`（`409 UPLOAD_TARGET_EXISTS`）；`file` 必须为 `/work/workspace/<subpath>` 或 `/work/inputs/<subpath>` 子路径，父目录须存在且目标非目录。
   - 流式接收并同步算 SHA-256（同时受 `X-AP-Upload-Deadline` 与 `sandbox.deadlineAt` 约束）：`directory` 解压至 `/work/.staging/<uploadKey>-<rand>/`（压缩 ≤ `128 MiB`、展开 ≤ `512 MiB`、条目 ≤ `20,000`、单文件 ≤ `128 MiB`、路径 ≤ `1024 B`、深度 ≤ `64`，空闲读超时 `30s`，拒绝越界软/硬链接与特殊文件）；`file` 写同目录临时文件（≤ `128 MiB`）。
   - 校验 SHA-256 匹配、未超 `X-AP-Upload-Deadline` / `sandbox.deadlineAt` 且未被 `stop` 取消 → `fsync` 暂存内容与目录 → 原子 `rename(2)` 发布至目标（若发布前已到上传截止则清理暂存、拒绝发布并落 `failed` / `UPLOAD_DEADLINE_EXCEEDED`）。
   - 再次短锁更新 `uploads[uploadKey]`：发布成功写 `status: "committed"`，确定发布前失败写 `status: "failed"`（附 `errorCode`），释放 `activeOp` 并重置 `idleSince`。
- **成功响应 `201 Created`**（重放 `200 OK`）：
  ```json
  {
    "uploadKey": "up-001",
    "mode": "directory",
    "target": "/work/workspace",
    "contentSha256": "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
    "status": "committed",
    "source": "sandbox",
    "compressedBytes": 4096,
    "uncompressedBytes": 16384,
    "entryCount": 2,
    "committedAt": "2026-12-24T12:01:00Z",
    "errorCode": null
  }
  ```

#### `GET /v1/uploads/{uploadKey}` 与 `POST /v1/uploads/{uploadKey}/fence-absent`

- `GET /v1/uploads/{uploadKey}`：短锁只读返回 `uploads[uploadKey]`（`status` 可为 `receiving` / `committed` / `failed`）；不存在精确返 `404 UPLOAD_NOT_FOUND`（与旧路由未实现的通用 `404 NOT_FOUND` 严格区分）。不扫描目录、不重置 `idleSince`。
- `POST /v1/uploads/{uploadKey}/fence-absent`（CP 超时 `5s`）：短锁内原子判断——若 `uploads[uploadKey]` 已存在，返回 `200 OK { "existed": true, "fenced": false, "upload": <UploadState> }`；若不存在，将 `uploadKey` 加入内存 `fencedUploads` 并返回 `200 OK { "existed": false, "fenced": true, "upload": null }`，阻止任何迟到上传穿透。CP 仅在 `GET /v1/uploads/{uploadKey}` 精确返回 `404 UPLOAD_NOT_FOUND` 时调用本端点，且确认 `{ existed: false, fenced: true }` 后在 CP 侧合成 `UploadReceipt.status = "failed"`、`errorCode = "UPLOAD_NOT_RECEIVED"`。

#### `POST /v1/exports`

请求体（`application/json`，最大 `16 KiB`，`additionalProperties: false`）：

```json
{
  "paths": ["workspace/out", "outputs/summary.json"],
  "exclude": ["node_modules", "workspace/out/tmp"],
  "format": "tar+gzip"
}
```

- **路径与排除规则**：
  - `paths`（1–64 项）：**相对 `/work` 的规范 POSIX 路径**（无前导 `/`、无 `.` / `..` / NUL），首段必须为 `workspace`、`outputs` 或 `inputs`（禁止 `.staging` 及 `/work` 外任何路径）。
  - `exclude`（0–32 项，同样相对 `/work`、无前导 `/` 与 `..`）：含 `/` 的条目按相对 `/work` 精确前缀匹配该路径及其全部后代；不含 `/` 的单段名匹配请求树内任意同名路径段（目录命中时直接剪枝不进入）。
- **活动互斥**：短锁登记 `activeOp = { kind: "export" }` 并释放锁，持续至流结束或中止，期间拒绝所有 `exec` 与 `upload`（`409 BUSY`）。
- **流式响应 `200 OK`**：
  - 头：`Content-Type: multipart/mixed; boundary=<boundary>`、`X-AP-Export-Format: multipart-tar-gzip-v1`、`X-AP-Source: sandbox`、`Cache-Control: no-store`。
  - **Part 1**（`name="archive"`，`application/gzip`）：规范 tar.gz 归档，**所有 tar 成员名均为相对 `/work` 的规范路径**（无前导 `/`、无 `..`），按 UTF-8 字节序排序。允许三类条目：常规文件、目录、解析目标留在导出根内的相对符号链接；拒绝绝对/越界符号链接与特殊文件（提交 `200` 前返 `422 SYMLINK_ESCAPES_ROOT` / `UNSUPPORTED_FILE_TYPE`）。限额：展开 ≤ `512 MiB`、压缩流 ≤ `256 MiB`、单文件 ≤ `128 MiB`、条目 ≤ `20,000`。
  - **Part 2**（`name="manifest"`，`application/json`）：仅在 Part 1 全部条目无错完成后写出，随后必须以标准结束分隔符 `--<boundary>--` 完整收尾：
    ```json
    {
      "manifestVersion": "v1",
      "complete": true,
      "source": "sandbox",
      "sandboxId": "11111111-1111-4111-8111-111111111111",
      "podUid": "22222222-2222-4222-8222-222222222222",
      "exportedAt": "2026-12-24T12:04:00Z",
      "archiveSha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      "archiveBytes": 512,
      "uncompressedBytes": 128,
      "entryCount": 3,
      "entries": [
        {
          "path": "workspace/out",
          "kind": "directory",
          "size": 0,
          "mode": "0755"
        },
        {
          "path": "workspace/out/latest",
          "kind": "symlink",
          "size": 0,
          "mode": "0777",
          "linkTarget": "result.txt"
        },
        {
          "path": "workspace/out/result.txt",
          "kind": "file",
          "size": 128,
          "mode": "0644",
          "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        }
      ]
    }
    ```
  - **提交响应头前错误码约定**：规范路径/项数/格式非法返 `400 INVALID_ARGUMENT`；活沙箱请求目标不存在精确返 `404 PATH_NOT_FOUND`（与通用路由 `404 NOT_FOUND` 区分）；越界链接或特殊文件返 `422 SYMLINK_ESCAPES_ROOT` / `422 UNSUPPORTED_FILE_TYPE`；展开/单文件/条目或请求体超限返 `413 PAYLOAD_TOO_LARGE`；活动冲突返 `409 BUSY`。
  - 流中途发生 I/O 错、超限、取消或截止时，daemon **绝不发出 `complete: true`**，直接中止连接（不追加错误 JSON 或关闭边界）并释放锁。

#### `GET /v1/files?path=outputs/answer.md`

- 仅一个 `path`，URL 解码后沿用导出路径规则（相对 `/work`，首段 `workspace`、`inputs`、`outputs`）。普通文件最大 128 MiB，含空文件；拒绝目录、特殊文件和任何一段符号链接。沿用导出错误码、`activeOp.kind=export`、300 秒总预算（不超过 `deadlineAt`）和 30 秒流式空闲预算，取消即释放，不重置 `idleSince`。
- 在同一打开的文件上按初始长度计算 SHA-256，再从头流式返回。`200 application/octet-stream` 必须附精确 `Content-Length`、小写 64 位十六进制 `X-AP-Content-SHA256`、`Cache-Control: no-store`，不得压缩或分段返回范围。CP 先验证身份和响应头，读至 EOF 并核对长度、摘要后才交付最后一块；空文件校验后才提交 200。中断直接截断，禁止追加 JSON。
- 这是 v1 增量能力。旧 daemon 的 `404 NOT_FOUND` 映射公开 `503 SANDBOX_UNAVAILABLE`，仅 `404 PATH_NOT_FOUND` 表示文件缺失。不自动改用归档或重建现场。

### 6.3 Exec 原子 Claim、异步泵、围栏、停止与日志

#### `POST /v1/execs`

CP 同步受理超时 `10s`。公开请求体上限 `2 MiB`；daemon 内部接收体允许在 `2 MiB` 之上保留 `4 KiB` 协议元数据余量（`execId`、`opKey`、`requestFingerprint`、`effectiveDeadlineAt`），避免因内部追加字段误拒满足公开合同上限的合法输入。请求体（`application/json`）：

```json
{
  "execId": "33333333-3333-4333-8333-333333333333",
  "opKey": "run-01:step-1",
  "requestFingerprint": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
  "argv": ["sh", "-c", "echo hello"],
  "cwd": "/work/workspace",
  "env": {
    "CI": "1"
  },
  "stdinBase64": "",
  "effectiveDeadlineAt": "2026-12-24T12:10:00.250Z",
  "injectGateway": false
}
```

- `effectiveDeadlineAt` 支持 `RFC3339Nano` 亚秒精度（同时兼容秒级 `RFC3339`），确保 `timeoutSeconds=1` 等短超时不因截断到秒被压缩，且始终受沙箱绝对 `deadlineAt` 封顶。

**两阶段执行流（短锁内零 I/O，并发停止与迟到启动不可穿透）**：
1. **短锁原子 Claim**：
   - 检查 `fencedExecs[execId]` → 存在返 `409 EXEC_FENCED`。
   - 检查 `execs[execId]` → 同指纹返 `200 OK` 当前 `ExecState`（含 `starting` / `running` / 终态）；异指纹返 `409 EXEC_CONFLICT`。
   - 检查 `len(execs) >= 256` → `422 EXEC_LIMIT_REACHED`。
   - 检查 `lifecycle == "running"` 且未过 `deadlineAt`、`activeOp == null`（忙返 `409 BUSY`，**不留 `execs[execId]`**）、`env` 不含 `AP_*`、`cwd` 路径合法；当 `injectGateway == false` 时严禁携带 `X-AP-Gateway-Token` 或 `X-AP-Gateway-URL` 内部头（出现即返 `400 INVALID_ARGUMENT`）；当 `injectGateway == true` 时，仅允许含网关能力的模式（`gateway-only` / `internet-gateway`）且同时携带合法单值 `X-AP-Gateway-URL` 与 `X-AP-Gateway-Token` 内部 mTLS 头（凭据不进 JSON 体、指纹、SQLite 或日志），在 `none`、`internet` 或缺少合法凭据时返 `422 INJECT_GATEWAY_DISALLOWED`。
   - **原子写入 `execs[execId]`（`status: "starting"`，启动前即可由 `GET` 观察，绝不提前标 `running`）** 与 `activeOp = { kind: "exec", id: execId }`，**释放锁**。
2. **锁外准备与受控 Spawn**：
   - 校验 `cwd` 为 `/work` 内受控安全路径（禁 `/work/.staging`、禁越界符号链接）下的已存在目录（缺失则锁内标 `not_started`、释放 `activeOp`、返 `422 EXEC_CWD_MISSING`）。
   - 构造白名单环境（**不遍历继承 daemon 进程环境，也不依赖镜像自带 `ENV`**）：按 `基础固定项（PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/work/bin:/work/tools/bin、HOME=/home/sandbox、TMPDIR=/tmp、LANG=C.UTF-8） → 创建时冻结并经受控变量 AP_DAEMON_TEMPLATE_ENV_B64（Base64 JSON，daemon 启动解析后立即 unset，规避 K8s $(...) 展开）传入的合法模板默认项 → 合法请求 env` 顺序合并，同名非保留项后者优先。平台固定 `HOME`、`TMPDIR`，禁止模板或请求覆盖 `HOME`、`TMPDIR` 与 `AP_*`，且绝不向子进程透传任何控制/TLS/Downward 变量。仅当本轮 `injectGateway == true` 且核验通过时，向该子进程注入 `AP_GATEWAY_URL` 与 `AP_GATEWAY_TOKEN`（普通命令不注入、daemon 不持久化令牌）。模板项与网关凭据均不混入调用方 `env` 指纹。
   - **可执行程序解析**：若 `argv[0]` 不含 `/`，按上述最终合并后的 `PATH` 与 `cwd` 做标准 POSIX `LookPath` 解析（不隐式使用 daemon 进程 `PATH`，与 `["sh", "-c", ...]`、`["python3", "run.py"]` 示例一致）；若含 `/`，按 `cwd`（相对路径）或直接（绝对路径）执行该路径；**绝不隐式套 shell**。
   - 预创建 `/run/ap-daemon/execs/<execId>/{stdout,stderr}.log`（受总量预算约束）。
   - **启动决定线性化点与取消交接（消除锁外 spawn 的 kill 竞态）**：
     - 获取短锁提交启动决定（线性化点）：若在此前已触发 `effectiveDeadlineAt`（超时）、`kill` 或 `stop`/`deadline_expired`（取消），则**不执行 `execve`**，按原因区分原子落终态（超时：`status: "timed_out"`, `timedOut: true`, `terminatedBy: "exec_timeout"` / `"sandbox_deadline"`；取消：`status: "cancelled"`, `terminatedBy: "caller_kill"` / `"sandbox_stop"`）、释放 `activeOp`、解锁并返回；否则原子置内部 `spawning = true`（对外仍呈 `status: "starting"`）并释放锁。
     - `spawning == true` 至 PID 发布前到达的 `kill`/`stop`/超时不在锁外抢发信号，也不提前释放 `activeOp`，而是在短锁内写入 `pendingCancel`（记录原因与 `gracePeriodSeconds`）。
     - 锁外以 `Setpgid: true` 调用 `execve` 后重新加短锁做原子交接：
       - **`execve` 失败**：原子落终态 `status: "failed"`、`errorCode: "EXEC_SPAWN_FAILED"`、`reapClean: true`、`finishedAt`，释放 `activeOp`（重置 `idleSince`），解锁并返回包含该终态的回执（绝不停留在 `starting`）。
       - **`execve` 成功**：发布 `pgid` 与 `startedAt`、清 `spawning`、将 `status` 推进为 `running`；若 `pendingCancel` 已置位，原子取出该取消意图，解锁后立即按原原因（保留 `timed_out` 与 `cancelled` 区分）对该 `pgid` 触发终止与 `pgreap`，`activeOp` 持续持至清场完成，不丢取消也不提前放槽。
3. **异步泵与立即 ACK**：
   - 后台独立协程分别异步泵入 `stdin`（写毕即关闭 stdin 管道，容忍子进程提前退出产生的 `EPIPE`）、异步排空/落盘 `stdout` 与 `stderr`、以及等待子进程退出并执行 `pgreap` 进程组/孤儿清场。
   - **不等子进程消费完 `stdin` 即返回 `202 Accepted`（携带当前 `ExecState`）**。若极快命令在返回前已结束，返回其真实终态（仍允许 `202`/`200`）；CP 写入 SQLite 必须做单调条件更新，防止迟到 `202` 覆盖已落库的终态。
- **`ExecState` 响应结构（`POST /v1/execs`、`GET /v1/execs/{execId}`、`POST .../kill` 及 `fence-absent` 命中复用同一结构）**：
  ```json
  {
    "execId": "33333333-3333-4333-8333-333333333333",
    "opKey": "run-01:step-1",
    "requestFingerprint": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
    "status": "running",
    "source": "sandbox",
    "exitCode": null,
    "signal": null,
    "timedOut": false,
    "terminatedBy": null,
    "stdoutBytes": 0,
    "stdoutRetainedBytes": 0,
    "stdoutTruncated": false,
    "stderrBytes": 0,
    "stderrRetainedBytes": 0,
    "stderrTruncated": false,
    "reapClean": null,
    "startedAt": "2026-12-24T12:02:00Z",
    "finishedAt": null,
    "errorCode": null
  }
  ```
  - **字段可空性与枚举**：
    - `status`：`starting` / `running` / `succeeded` / `failed` / `timed_out` / `cancelled` / `not_started`（daemon 不发射 `unknown` 或 `lost`，两者由 CP 在失联收敛超时或 K8s 确认原 Pod 终止/消失后合成）。
    - `source`：恒为 `"sandbox"`。
    - `exitCode`：`integer | null`（正常退出为非负整数；在途、被信号终止、`EXEC_SPAWN_FAILED` 或 `not_started` 时为 `null`）。
    - `signal`：`integer | null`（被信号终止时为正 Linux 信号编号，其余为 `null`）。
    - `timedOut`：`boolean`（仅当 `status == "timed_out"` 时为 `true`）。
    - `terminatedBy`：`null` / `"caller_kill"` / `"exec_timeout"` / `"sandbox_deadline"` / `"sandbox_stop"`。
    - `stdoutBytes` / `stderrBytes`：总产出字节数；`stdoutRetainedBytes` / `stderrRetainedBytes`：实际落盘留存字节数（`<=` 总产出）；`stdoutTruncated` / `stderrTruncated`：任一上限耗尽截断时为 `true`。
    - `reapClean`：`boolean | null`（`starting`/`running` 时为 `null`；清场干净或未 spawn 失败时为 `true`；清场超时置 `unhealthy` 时为 `false`）。
    - `startedAt`：`RFC3339 | null`（`execve` 成功后写入，`starting`/`not_started`/启动前取消或 `execve` 失败为 `null`）；`finishedAt`：`RFC3339 | null`（终态写入，在途为 `null`）。
    - `errorCode`：`string | null`（正常或普通非零退出为 `null`；异常终态含 `"EXEC_CWD_MISSING"`、`"EXEC_SPAWN_FAILED"`、`"REAP_FAILED"` 等稳定错误码）。
  - **与 CP 公开 `ExecView` 的映射**：CP 原样透传上述 daemon 字段，额外补充 CP 自有字段（`sandboxId`、`cwd`、`timeoutSeconds`、`injectGateway`、`createdAt`、`contentAvailable`、`waitTimedOut`）及 CP 侧终态枚举（`unknown`、`lost`）。
- **日志总预算与截断**：
  - `/run/ap-daemon` 卷容量 `256 MiB`：预留 `64 MiB` 运行余量，全沙箱跨所有 Exec 的持久化日志总量上限为 **`192 MiB`**；单条 Exec 的 `stdout`、`stderr` 各自独立上限 **`16 MiB`**（同时受全沙箱剩余 `192 MiB` 预算约束）。
  - 任一上限耗尽时，置对应 `Truncated = true`，停止继续写盘但**持续排空管道直至 EOF**（防止子进程阻塞），准确累加 `stdoutBytes`/`stderrBytes`（总产出）与 `RetainedBytes`（已留存）。
- **进程组清场**：子进程退出、到 `effectiveDeadlineAt` 或 `kill` 后，向进程组及被 PID 1 领养的孤儿后代（在 leader `cmd.Wait` 回收后，仅扫描 `/proc/self/task/*/children` 逐一处理，**严禁调用 `kill(-1)` 广播无关进程**）发 `SIGTERM`（超时/kill 时）→ 宽限期 → `SIGKILL` 并完整 `wait` 直至无残余子进程。清场干净置 `reapClean: true` 并释放 `activeOp`（重置 `idleSince`）；若 `5s` 清场上限内无法确认干净，记录 `reapClean: false`、`errorCode: "REAP_FAILED"`（且自然退出不得标为 `succeeded`），置 `lifecycle = "unhealthy"` 拒绝后续新 Exec，交由 CP 回收沙箱。

#### `GET /v1/execs`、`GET /v1/execs/{execId}`、`POST /v1/execs/{execId}/fence-absent`、`POST /v1/execs/{execId}/kill`、`GET /v1/execs/{execId}/logs`

- **`GET /v1/execs`**（仅 CP 内部使用，不暴露公开端点；CP 超时 `5s`，独立响应上限 `512 KiB`）：短锁只读返回 `{ "items": [<ExecState>, ...] }`，包含本实例内存 `execs` 表中全部记录（至多 `256` 条元数据，零输入与日志正文）。供 CP 在 `ready` 后台换轮/空闲核对与 `terminating` 删 Pod 前以**一次 K8s 核验 + 一次 RPC** 完整补查全部未终结轮次，不重置 `idleSince`。
- **`GET /v1/execs/{execId}`**：可选 `waitMs`（`0..30000`，默认 `0`；越界 `400`）。`starting`/`running` 时阻塞等待至终态或到期，返回 `200 OK` `ExecState`；不存在返 `404 EXEC_NOT_FOUND`。不重置 `idleSince`。
- **`POST /v1/execs/{execId}/fence-absent`**（CP 超时 `5s`）：与 `POST /v1/execs` 共用同一短锁严格互斥——若 `execs[execId]` 已存在（含 `starting`），返回 `200 OK { "existed": true, "fenced": false, "exec": <ExecState> }`；若不存在，将 `execId` 写入内存 `fencedExecs` 并返回 `200 OK { "existed": false, "fenced": true, "exec": null }`，任何迟到 `POST /v1/execs` 一律返回 `409 EXEC_FENCED`。
- **`POST /v1/execs/{execId}/kill`**（CP 超时 `5s`）：请求 `{ "gracePeriodSeconds": 2 }`（`0..10`）。已终态幂等返 `200 OK`（保留既有 `timed_out` / `cancelled` / `failed` 等归因）；`starting` 且位于启动线性化点之前则标记取消阻断 `execve`（`cancelled`, `terminatedBy: "caller_kill"`）并返 `202`；`starting` 且已进入 `spawning`（PID 尚未发布）则在短锁内记录 `pendingCancel`（`caller_kill`, `gracePeriodSeconds`）交由 `execve` 返回时原子交接终止并返 `202`（不丢取消、不提前释放 `activeOp`）；`running` 则向 `pgid` 发 `SIGTERM`→宽限→`SIGKILL` 并返 `202`；不存在返 `404 EXEC_NOT_FOUND`。
- **`GET /v1/execs/{execId}/logs`**：查询 `stream=stdout|stderr`（必填）、`offset`（默认 `0`）、`maxBytes`（默认 `1 MiB`，上限 `4 MiB`）。成功 `200 OK` `application/octet-stream`，`Cache-Control: no-store`，头含 `X-AP-Stream`、`X-AP-Offset`、`X-AP-Next-Offset`、`X-AP-Total-Bytes`（`retainedBytes`）、`X-AP-Emitted-Bytes`、`X-AP-Truncated`、`X-AP-EOF`（仅终态且 `nextOffset == totalBytes` 为 `true`）、`X-AP-Slice-SHA256`、`X-AP-Source: sandbox`。`offset > totalBytes` 返 `416 LOG_OFFSET_OUT_OF_RANGE`。不重置 `idleSince`。
