# AP Sandbox CP ↔ Daemon 内部协议 v1

本协议是控制面（CP）与沙箱容器内静态 Go 守护进程 `ap-sandbox-daemon` 之间的私网控制与数据面合同，对应 [ADR 0038](../../../../docs/adr/0038-ephemeral-sandbox-domain.md)、总体设计 [#576](https://github.com/lorelum/agent-platform/issues/576) 及切片 A1–A5（[#577](https://github.com/lorelum/agent-platform/issues/577)、[#578](https://github.com/lorelum/agent-platform/issues/578)、[#579](https://github.com/lorelum/agent-platform/issues/579)）。

- **调用方向**：严格单向 `CP → Sandbox Pod (:4701)`。客户端绝不直连 Pod；Sandbox Pod 不主动回连 CP。
- **事实边界**：daemon 与工作负载共享容器 UID，daemon 回报的所有命令退出状态、日志与文件清单均标为 `source: "sandbox"`，不宣称独立防篡改审计。

---

## 1. 传输安全、实例 mTLS 与无循环依赖启动

### 1.1 独立信任根（与常驻 Worker Bridge 完全隔离）

Sandbox 使用独立于 [Worker Bridge v2](../../../worker-bridge/v2/protocol.md) 的两套自签名根 CA，分别保存在 CP 侧受控 Secret，不共享私钥、不复用权限：

| 证书角色 | 持有方 | 用途与约束 |
| --- | --- | --- |
| **Sandbox Server Signing CA** (`server-ca.crt` / `server-ca.key`) | 仅 CP Secret | 建 Pod 前为每个不可复用 `sandboxId` 签发实例服务端叶证书；私钥永不进入任何 Sandbox Pod |
| **Sandbox Client CA** (`client-ca.crt`) + **CP Client Leaf** (`tls.crt` / `tls.key`) | CP Secret 持叶与私钥；仅公开 `client-ca.crt` 投影进 Sandbox Pod | CP 拨号 daemon 的双向 TLS 身份；CP 客户端私钥永不进入 Sandbox Pod |

- **实例服务端叶证书**（建 Pod 前签发，**不预设 Pod IP 或 Pod UID**，消除循环依赖）：
  - `ExtKeyUsage`：仅 `ServerAuth`
  - **唯一 URI SAN**：`spiffe://agent-platform/sandbox/instance/<sandboxId>`（`<sandboxId>` 为小写 UUID）
  - **DNS SAN**：`<sandboxId>.sandbox.ap.internal`（合成实例 SNI，用于 TLS `ServerName` 主机名校验）
  - 有效期：`NotBefore = now - 2m`，`NotAfter = min(deadlineAt + 1h, now + 24h, serverCA.NotAfter)`
  - 挂载至 Pod 只读卷 `/run/ap-tls/`（`tls.crt`、`tls.key`、`client-ca.crt`，权限 `0400`），daemon 启动时读入内存，**绝不写入环境变量、日志或 SQLite**。
- **CP 客户端叶证书**：
  - `ExtKeyUsage`：仅 `ClientAuth`
  - **唯一 URI SAN**：`spiffe://agent-platform/sandbox/control-plane`

### 1.2 监听与双向核验（Fail-Closed）

- **监听**：daemon 仅监听容器网络接口的 HTTPS（TLS 1.3，HTTP/1.1）固定端口 **`4701`**。未认证连接在 TLS 握手阶段直接拒绝。
- **CP 拨号核验**：
  1. 目标 IP 仅来自受控 Kubernetes API 观测到的该 Pod IP，绝不接受调用方输入。
  2. 拨号时设置 TLS `ServerName = <sandboxId>.sandbox.ap.internal`，**禁止跨实例复用连接池**（每个 `(sandboxId, podUid)` 独立 transport 或 `DisableKeepAlives` + 严格对端校验）。
  3. 强制校验证书链（仅信任 Sandbox Server Signing CA）、有效期、主机名、显式 `ServerAuth`，以及**唯一 URI SAN 精确等于 `spiffe://agent-platform/sandbox/instance/<sandboxId>`**。
- **daemon 服务端核验**：
  1. 强制 `RequireAndVerifyClientCert`（TLS 1.3），信任根仅为挂载的 `client-ca.crt`。
  2. 强制校验证书链、有效期、显式 `ClientAuth`，以及**唯一 URI SAN 精确等于 `spiffe://agent-platform/sandbox/control-plane`**。
- **CP 重启恢复**：CP 重启后从受控 Secret 重载 Server Signing CA 与 CP Client Leaf，从 SQLite 恢复 `(sandboxId, podUid, podIP)` 即可无损重连在线现场，无需重建 Pod。

---

## 2. 协议版本、每请求身份头与升级策略

### 2.1 强制头字段

daemon 启动时通过 Kubernetes Downward API（`metadata.uid`）读取自身 `podUid`，并从启动配置读取不可变的 `sandboxId`、`deadlineAt`、`idleTimeoutSeconds`（所有控制变量在启动时读入内存，**绝不进入任何 Exec 子进程环境**）。

**所有 CP → daemon 请求**必须携带：

| 请求头 | 规则 |
| --- | --- |
| `X-AP-Sandbox-Protocol` | 必填，当前唯一支持值 `v1` |
| `X-AP-Sandbox-ID` | 必填，小写 UUID，精确匹配本实例 `sandboxId` |
| `X-AP-Pod-UID` | 必填，非空字符串，精确匹配 daemon Downward API `podUid` |
| `X-AP-Trace-ID` | 可选，CP 关联日志追踪 ID（1–64 ASCII 字符） |

**所有 daemon → CP 响应**（包括协议可解析的错误响应）必须回显：

- `X-AP-Sandbox-Protocol: v1`
- `X-AP-Sandbox-ID: <daemonSandboxId>`
- `X-AP-Pod-UID: <daemonPodUid>`

CP 收到响应后必须二次校验回显的三个头字段与预期完全一致；任何缺失或不匹配均视为对端身份或版本校验失败，**绝不视为 `ready` 或操作成功**。

### 2.2 身份与版本拒绝（校验顺序优先于任何状态或文件访问）

| 检查项 | 失败响应 | 语义 |
| --- | --- | --- |
| 缺少或不支持 `X-AP-Sandbox-Protocol` | `426 Upgrade Required`，`code: "PROTOCOL_VERSION_UNSUPPORTED"`，附 `supportedVersions: ["v1"]` | 明确拒绝，不做静默降级或协商 |
| `X-AP-Sandbox-ID` 不匹配 | `409 Conflict`，`code: "INSTANCE_MISMATCH"` | 拒绝错连或 IP 复用 |
| `X-AP-Pod-UID` 不匹配 | `409 Conflict`，`code: "POD_UID_MISMATCH"` | 拒绝同名不同 UID 的替代 Pod |

### 2.3 在途升级策略

- 不允许在 `v1` 内引入破坏性字段变更或静默改变状态机语义；向后兼容的新增可选字段须保留旧默认行为。
- 未来引入 `v2` 时仅允许二选一：
  1. **双版本兼容**：CP 同时保留 `v1` 客户端（服务已固定 `v1` daemon digest 的在途沙箱）与 `v2` 客户端（服务新出队沙箱）；
  2. **停受理排空**：先停止 Sandbox 新建与出队，待所有在途 `v1` Pod 完成并回收后，再升级 CP 与固定的 daemon digest。

---

## 3. 容器布局、路径隔离与安全上下文约束

A2 在目标集群实测一次后冻结唯一部署布局（`ImageVolume` 直启或受信任 init 复制静态二进制至专用只读卷），不维护两套并行运行代码。容器必须满足：

- `restartPolicy: Never`（防止同 Pod UID 内重启丢失 `/run/ap-daemon` 去重表或现场状态）；
- 独立 PID 命名空间，daemon 为 **PID 1**，负责回收孤儿进程；
- 非 root 数字 UID/GID、`allowPrivilegeEscalation: false`、`capabilities.drop: ["ALL"]`、`seccompProfile: RuntimeDefault`、`readOnlyRootFilesystem: true`、`automountServiceAccountToken: false`、`enableServiceLinks: false`。

| 挂载路径 | 类型与权限 | 用途 | 文件 API 可访问 |
| --- | --- | --- | --- |
| `/opt/ap` | 只读（唯一冻结布局） | `ap-sandbox-daemon` 二进制及固定只读资产 | **严禁** |
| `/run/ap-tls` | 只读 Secret 投影（`0400`） | 实例 TLS 证书、私钥与 `client-ca.crt` | **严禁** |
| `/run/ap-daemon` | 独立可写 `emptyDir`（含 `sizeLimit`） | 持久状态、上传回执、Exec 去重/墓碑、分流日志、封锁记录 | **严禁** |
| `/work` | 单一可写 `emptyDir`（含 `sizeLimit`） | 工作卷根目录 | 仅限允许子根 |
| `/work/workspace` | 位于 `/work` 内，**默认不预建** | 首次目录上传原子 `rename(2)` 目标与默认工作目录 | 上传 / 导出允许 |
| `/work/inputs` | 位于 `/work` 内，启动预建空目录 | 配置文件与只读/辅助输入 | 上传允许；导出允许 |
| `/work/outputs` | 位于 `/work` 内，启动预建空目录 | 工作负载输出目录 | 导出允许（上传禁用） |
| `/work/.staging` | 位于 `/work` 内，启动预建（同文件系统） | 上传暂存目录，保障原子 `rename(2)` | **严禁** |
| `/tmp`、`$HOME`（`/home/sandbox`） | 独立可写挂载 | 临时文件与工作负载家目录 | **严禁** |

- **启动工作目录**：daemon 进程自身从始终存在的目录（如 `/run/ap-daemon` 或 `/work`）启动，**绝不预建 `/work/workspace`**。
- **路径约束**：所有文件操作使用 POSIX 规范路径，禁止 `..`、NUL 字节、越界符号链接与非常规特殊文件（设备、FIFO、Socket），优先使用 `openat`/`O_NOFOLLOW` 或逐段 `lstat` 校验确保解析停留在允许根内。

---

## 4. daemon 状态机、单活动互斥与原子条件空闲封锁（A2/A3 接缝）

### 4.1 内存临界区与状态模型

daemon 维护受短互斥锁保护的状态对象（**绝不跨网络/磁盘 I/O 或子进程等待持锁**，确保状态查询、显式停止与绝对截止随时响应）：

- `lifecycle`：`running` | `idle_fenced` | `stopping` | `deadline_expired` | `unhealthy`
- `activeOp`：`null` 或 `{ "kind": "upload" | "export" | "exec", "id": "<uploadKey|exportId|execId>", "startedAt": "<RFC3339>" }`
- `idleSince`：单调时钟 + UTC 时间戳。
  - **初始计时点**：daemon 完成自检进入 `running` 准备响应 `/v1/ready` 的时刻。
  - **重置时机**：**仅当**一次已登记的活动操作从活跃转为结束释放 `activeOp`（上传提交/失败、导出完成/中断、Exec 结束且清场完成）时，将 `idleSince` 更新为释放时刻。
  - **严禁续期**：`GET /v1/ready`、`GET /v1/status`、`GET /v1/uploads/{key}`、`GET /v1/execs/{id}`、`GET /v1/execs/{id}/logs` 等只读操作**绝不修改 `idleSince`**。

### 4.2 单活动登记与空闲封锁的原子仲裁规则

**规则 A — 登记新活动（上传、稳定导出、Exec 入口均在短锁内执行）**：

1. 若 `lifecycle != "running"`：按当前状态拒绝——`idle_fenced` → `409 IDLE_FENCED`，`stopping` → `409 STOPPING`，`deadline_expired` → `409 DEADLINE_EXPIRED`，`unhealthy` → `500 DAEMON_UNHEALTHY`。
2. 若当前单调/墙钟时间已达 `deadlineAt`：原子置 `lifecycle = "deadline_expired"`，触发异步停机流程，返回 `409 DEADLINE_EXPIRED`。
3. 若 `activeOp != null`：立即拒绝 **`409 BUSY`**（返回当前 `activeOp` 摘要；daemon 内**不建第二层排队队列**）。
4. 否则原子写入 `activeOp`，释放互斥锁后执行耗时 I/O 或子进程。操作范围覆盖：
   - 上传：从请求体流式接收至原子提交/失败清理完成；
   - 稳定导出：从扫描清单至流结束/中断（**期间禁止所有 Exec 与上传**）；
   - Exec：从写去重记录与拉起进程至进程退出及进程组/孤儿清场完成。

**规则 B — 条件空闲封锁（`POST /v1/lifecycle/idle-fence` 与 daemon 本地空闲检测共享同一原子判断）**：

1. 获取短互斥锁。
2. 若 `lifecycle == "idle_fenced"`：幂等返回 **`200 OK`** `{ "fenced": true, "reason": "idle_timeout", "fencedAt": "...", "idleSince": "..." }`（已封锁状态可重复查询）。
3. 若 `lifecycle` 已是 `deadline_expired` / `stopping` / `unhealthy`：返回 **`200 OK`**，附实际 `reason`（`deadline_exceeded` / `explicit_stop` / `daemon_unhealthy`）。
4. 若 `activeOp != null`：**活动先赢**，不封锁，返回 **`409 BUSY`** `{ "fenced": false, "activeOp": {...}, "idleSince": "..." }`。
5. 若 `now - idleSince < idleTimeout`：**尚未到空闲阈值**，不封锁，返回 **`409 NOT_IDLE`** `{ "fenced": false, "idleSince": "...", "idleRemainingMs": <int> }`。
6. 否则（无活动且已超 `idleTimeout`）：**空闲先赢**，原子置 `lifecycle = "idle_fenced"`，记录 `fencedAt` 并落盘 `/run/ap-daemon/fence.json`，拒绝后续一切写/导出/执行操作，返回 **`200 OK`** `{ "fenced": true, "reason": "idle_timeout", "fencedAt": "...", "idleSince": "..." }`。

> **CP 回收责任（A3）**：CP 仅在收到 `200 { "fenced": true, "reason": "idle_timeout" }`（或在 `GET /v1/status` 观测到 `lifecycle: "idle_fenced"`）后，方可以 `idle_timeout` 将沙箱转入 `terminating` 并按 UID 删除 Pod。收到 `409 BUSY`、`409 NOT_IDLE`、连接超时或网络中断**绝不得视为空闲封锁成功**，也不得凭 CP 侧陈旧时间戳单方面删 Pod。

### 4.3 无条件停止与本地绝对截止

- **`POST /v1/lifecycle/stop`（显式停止）**与**本地 `deadlineAt` 到期**均不受 `activeOp` 阻塞：
  - 原子切换 `lifecycle`（`stopping` 或 `deadline_expired`），立即取消在途上传/导出上下文（清理 `.staging` 残留），对在途 Exec 发送 `SIGTERM` → 宽限期 → `SIGKILL` 并回收进程组/孤儿，写 `/run/ap-daemon/shutdown.json` 后退出。
- **本地绝对截止（CP 离线兜底）**：
  - daemon 依据启动时固化的 `deadlineAt` 与对应单调时长（防止墙钟回拨失效）在本地独立计时。即便 CP 离线或网络失联，正常 daemon 到达 `deadlineAt` 后自动中止全部活动并以退出码 **`124`** 退出（显式 `stop` / `idle_fenced` 优雅退出码为 **`0`**；异常崩溃为其他非零码）。
  - 因 `restartPolicy: Never`，容器退出后 kubelet 不重启，CP 恢复后依据 kubelet 容器终态与时间记录 `deadline_exceeded` / `oom_killed` / `pod_lost` 并完成清理。

---

## 5. 内部错误结构

所有非 2xx JSON 响应（除纯流式下载已提交 `200` 后的中止外）使用统一结构：

```json
{
  "code": "BUSY",
  "message": "another operation is currently active",
  "details": {
    "activeOp": {
      "kind": "upload",
      "id": "up-001",
      "startedAt": "2026-12-24T12:00:01Z"
    }
  }
}
```

`message` 须脱敏，禁止包含私钥、凭据路径、环境变量值或宿主敏感细节。

---

## 6. 端点规范（`:4701/v1/*`）

| 切片 | 方法与路径 | 用途 | 是否重置 `idleSince` |
| --- | --- | --- | --- |
| **A2** | `GET /v1/ready` | 就绪握手与布局核验 | 否 |
| **A2** | `GET /v1/status` | 查询 daemon 生命周期、当前活动与封锁状态 | 否 |
| **A2** | `POST /v1/lifecycle/idle-fence` | 原子条件空闲封锁 | 否 |
| **A2** | `POST /v1/lifecycle/stop` | 无条件停止并退出 | 否 |
| **A4** | `POST /v1/uploads/{uploadKey}` | 流式接收、校验摘要并原子提交上传 | 结束释放时重置 |
| **A4** | `GET /v1/uploads/{uploadKey}` | 只读查询已持久化的上传回执 | 否 |
| **A4** | `POST /v1/exports` | 占锁稳定导出（`multipart/mixed` 归档 + 末尾完成清单） | 结束释放时重置 |
| **A5** | `POST /v1/execs` | 同步受理并启动单前台 Exec | 结束且清场后重置 |
| **A5** | `GET /v1/execs/{execId}` | 查询指定 Exec 状态（支持有界 `waitMs`） | 否 |
| **A5** | `POST /v1/execs/{execId}/fence-absent` | 原子核验 `execId` 是否存在；不存在则落拒绝墓碑 | 否 |
| **A5** | `POST /v1/execs/{execId}/kill` | 显式终止在途 Exec 并回收进程组 | 否（由 Exec 释放触发） |
| **A5** | `GET /v1/execs/{execId}/logs` | 按流与字节偏移读取持久化日志切片 | 否 |

### 6.1 A2 端点详情

#### `GET /v1/ready`

CP 超时预算：`5s`。daemon 核验：`/work` 与 `/work/.staging` 可写、`/run/ap-daemon` 可写、`/work/workspace` 尚未预建（首次就绪核验）、本地 `deadlineAt` 未过期且 `lifecycle == "running"`。

- **成功 `200 OK`**：
  ```json
  {
    "protocolVersion": "v1",
    "sandboxId": "11111111-1111-4111-8111-111111111111",
    "podUid": "22222222-2222-4222-8222-222222222222",
    "daemonVersion": "0.1.0",
    "lifecycle": "running",
    "deadlineAt": "2026-12-24T12:30:00Z",
    "idleTimeoutSeconds": 300,
    "idleSince": "2026-12-24T12:00:05Z",
    "serverTime": "2026-12-24T12:00:06Z",
    "workRoot": "/work",
    "workspacePreexisting": false,
    "activeOp": null
  }
  ```
- **失败**：`409`（`INSTANCE_MISMATCH` / `POD_UID_MISMATCH` / `IDLE_FENCED` / `STOPPING` / `DEADLINE_EXPIRED`）、`426`（`PROTOCOL_VERSION_UNSUPPORTED`）、`503`（`LAYOUT_NOT_READY` / `DAEMON_UNHEALTHY`）。

#### `GET /v1/status`

CP 超时预算：`5s`。返回当前原子快照：

```json
{
  "lifecycle": "idle_fenced",
  "activeOp": null,
  "idleSince": "2026-12-24T12:00:05Z",
  "fencedAt": "2026-12-24T12:05:06Z",
  "fenceReason": "idle_timeout",
  "deadlineAt": "2026-12-24T12:30:00Z",
  "serverTime": "2026-12-24T12:05:07Z"
}
```

#### `POST /v1/lifecycle/idle-fence`

CP 超时预算：`5s`。请求体可选：`{}`。
- `200 OK`：`{ "fenced": true, "reason": "idle_timeout", "fencedAt": "2026-12-24T12:05:06Z", "idleSince": "2026-12-24T12:00:05Z" }`（或已处于 `deadline_exceeded` / `explicit_stop` / `daemon_unhealthy` 时的真实 `reason`）。
- `409 Conflict`：`code: "BUSY"`（附 `details.activeOp`）或 `code: "NOT_IDLE"`（附 `details.idleSince` 与 `details.idleRemainingMs`）。

#### `POST /v1/lifecycle/stop`

CP 超时预算：`5s`。请求体：
```json
{
  "reason": "deleted_by_caller",
  "gracePeriodSeconds": 2
}
```
`reason` 枚举：`deleted_by_caller` | `deadline_exceeded` | `write_fence_timeout` | `idle_timeout`。`gracePeriodSeconds` 范围 `0..10`，默认 `2`。
- `200 OK`：`{ "accepted": true, "lifecycle": "stopping", "reason": "deleted_by_caller", "stoppedAt": "2026-12-24T12:06:00Z" }`。daemon 发出响应后完成清场并退出。

### 6.2 A4 端点详情（上传与稳定导出）

#### `POST /v1/uploads/{uploadKey}`

- **必填请求头**：
  - `X-AP-Upload-Mode`：`directory` | `file`
  - `X-AP-Upload-Target`：规范 POSIX 路径。`directory` 允许 `/work/workspace` 或 `/work/inputs/<subpath>`；`file` 允许 `/work/inputs/<subpath>` 或 `/work/workspace/<subpath>`（禁止覆盖挂载根 `/work` 及 `/work/.staging`、`/work/outputs`、`/opt/ap`、`/run/ap-daemon` 等受禁路径）。
  - `X-AP-Content-SHA256`：原始请求体字节的小写 64 位十六进制 SHA-256。
  - `Content-Type`：`directory` 必须为 `application/gzip`（gzip 压缩的 POSIX tar）；`file` 必须为 `application/octet-stream`。
- **执行流程**：
  1. **优先检查持久化回执** `/run/ap-daemon/uploads/<uploadKey>.json`（优先于目标已存在检查）：
     - 若已存在且 `(mode, target, contentSha256)` 完全一致 → 直接返回 `200 OK` 原回执（不重读当前目录、不重写文件）。
     - 若已存在且任一参数不同 → 返回 `409 UPLOAD_CONFLICT`。
  2. 获取单活动锁（`kind: "upload"`；冲突返 `409 BUSY`，已封锁返 `409 IDLE_FENCED`）。
  3. 预检目标：
     - `directory`：目标路径**必须尚不存在**（父目录须存在；允许 `/work/workspace` 不存在以便首次原子发布），已存在或非空直接释放锁并返回 `409 UPLOAD_TARGET_EXISTS`（绝不做目录合并覆盖）。
     - `file`：父目录必须存在且为目录（不含符号链接逃逸）；同目录创建临时文件并原子 `rename(2)` 替换单个常规文件（目标若为目录返 `409 UPLOAD_TARGET_EXISTS`）。
  4. 流式接收并同步计算 SHA-256：
     - `directory` 解压至 `/work/.staging/<uploadKey>-<rand>/`，严格执行限额（压缩 ≤ 128 MiB、展开 ≤ 512 MiB、条目 ≤ 20,000、单文件 ≤ 128 MiB、路径 ≤ 1024 B、深度 ≤ 64，空闲读超时 30s），拒绝绝对符号链接、越界相对符号链接、越界硬链接、设备/FIFO/Socket。
     - 校验流结束时计算的 SHA-256 == `X-AP-Content-SHA256`；不符则删除暂存、释放锁并返回 `422 DIGEST_MISMATCH`。
     - `fsync` 暂存内容与目录 → 原子 `rename(2)` 到目标路径 → 原子写入并 `fsync` 回执 `/run/ap-daemon/uploads/<uploadKey>.json` → 释放锁。
- **成功响应 `201 Created`**（幂等重放为 `200 OK`）：
  ```json
  {
    "uploadKey": "up-001",
    "mode": "directory",
    "target": "/work/workspace",
    "contentSha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
    "status": "committed",
    "source": "sandbox",
    "compressedBytes": 4096,
    "uncompressedBytes": 16384,
    "entryCount": 12,
    "committedAt": "2026-12-24T12:01:00Z"
  }
  ```
- **错误**：`400`（参数/头非法）、`409`（`BUSY` / `IDLE_FENCED` / `UPLOAD_CONFLICT` / `UPLOAD_TARGET_EXISTS`）、`413`（`UPLOAD_TOO_LARGE` / `TOO_MANY_ENTRIES`）、`415`（`UNSUPPORTED_MEDIA_TYPE`）、`422`（`DIGEST_MISMATCH` / `ARCHIVE_INVALID`）。

#### `GET /v1/uploads/{uploadKey}`

只读返回 `/run/ap-daemon/uploads/<uploadKey>.json`（`200 OK` 同上结构），不存在返回 `404 UPLOAD_NOT_FOUND`。不扫描目标目录、不重置 `idleSince`。

#### `POST /v1/exports`

- **请求体**（`application/json`，最大 16 KiB）：
  ```json
  {
    "paths": ["/work/workspace", "/work/outputs/summary.json"],
    "exclude": ["node_modules", ".git/objects"],
    "format": "tar+gzip",
    "maxUncompressedBytes": 536870912
  }
  ```
  `paths` 仅允许 `/work/workspace`、`/work/outputs`、`/work/inputs` 及其合法子路径，禁止 `/work/.staging`、`/opt/ap`、`/run/ap-daemon`、`/run/ap-tls`、`$HOME`、`/proc` 与容器根。
- **活动互斥**：获取单活动锁（`kind: "export"`），**持有至整个响应流写出完成或中止**，期间拒绝一切 `exec` 与 `upload`（返回 `409 BUSY`）。
- **前置校验失败（未提交 `200` 前）**：`400`（非法路径/排除项）、`404`（`PATH_NOT_FOUND`）、`409`（`BUSY` / `IDLE_FENCED`）、`413`（`EXPORT_TOO_LARGE`）、`422`（`UNSUPPORTED_FILE_TYPE` / `SYMLINK_ESCAPES_ROOT`）。
- **流式响应 `200 OK`**：
  - 响应头：
    - `Content-Type: multipart/mixed; boundary=<boundary>`
    - `X-AP-Export-Format: multipart-tar-gzip-v1`
    - `X-AP-Source: sandbox`
    - `Cache-Control: no-store`
  - **Part 1**（`Content-Disposition: attachment; name="archive"; filename="export.tar.gz"`，`Content-Type: application/gzip`）：流式写出规范 tar.gz 归档（路径按 UTF-8 字节序排序，保留权限位与树内相对符号链接），边写边算 `archiveSha256`、`archiveBytes` 与逐文件 `sha256`。
  - **Part 2**（`Content-Disposition: inline; name="manifest"`，`Content-Type: application/json`）：**仅在 Part 1 全部条目无错且未超限时写出**：
    ```json
    {
      "manifestVersion": "v1",
      "complete": true,
      "source": "sandbox",
      "sandboxId": "11111111-1111-4111-8111-111111111111",
      "podUid": "22222222-2222-4222-8222-222222222222",
      "exportedAt": "2026-12-24T12:04:00Z",
      "archiveSha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      "archiveBytes": 12345,
      "uncompressedBytes": 45678,
      "entryCount": 4,
      "entries": [
        {
          "path": "/work/workspace/result.txt",
          "kind": "file",
          "size": 128,
          "mode": "0644",
          "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        }
      ]
    }
    ```
  - **流中途失败语义**：若在提交 `200` 后遇到 I/O 错误、超限、取消或截止，daemon **绝不发出 `complete: true` 的 Part 2**，直接中止流（或写出 `complete: false, errorCode: "..."` 的 Part 2 后关闭连接）并释放锁。CP 原样透传流与 boundary，不整包缓存在内存。

### 6.3 A5 端点详情（Exec 同步受理、墓碑、停止与日志）

#### `POST /v1/execs`

CP 同步受理超时：`10s`。请求体（`application/json`，最大 2 MiB）：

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
  "effectiveDeadlineAt": "2026-12-24T12:10:00Z",
  "injectGateway": false
}
```

- **校验与去重（短锁内原子执行）**：
  1. 检查 `/run/ap-daemon/execs/<execId>.fenced` 缺失墓碑：存在则拒绝 `409 EXEC_FENCED`（防止 `fence-absent` 之后迟到请求被启动）。
  2. 检查 `/run/ap-daemon/execs/<execId>/meta.json`：
     - 已存在且 `requestFingerprint` 相同 → 幂等返回 `200 OK` 当前 `ExecState`（不双启）。
     - 已存在且 `requestFingerprint` 不同 → 返回 `409 EXEC_CONFLICT`。
  3. 检查已登记 Exec 总数（上限 `256`；超限返 `422 EXEC_LIMIT_REACHED`）。
  4. 检查 `lifecycle`、`activeOp`（冲突返 `409 BUSY`）、`injectGateway`（无网实例一律 `422 INJECT_GATEWAY_DISALLOWED`）、`env`（禁止 `AP_*` 键）、`cwd`（须位于 `/work` 下且当前为已存在目录，缺失返 `422 EXEC_CWD_MISSING`）。
  5. 原子登记 `activeOp = { kind: "exec", id: execId }`，写入并 `fsync` `/run/ap-daemon/execs/<execId>/meta.json`（状态 `running`），构造白名单子进程环境（仅基础 `PATH`/`HOME`/`TMPDIR`/`LANG` + 请求 `env`，**不含任何控制/TLS/Downward API 变量**），在独立进程组（`Setpgid: true`）直接 `execve(argv[0], argv)` 启动子进程（绝不隐式套 shell），写入 `stdin` 后关闭子进程 stdin 管道。
- **成功响应 `202 Accepted`**（幂等命中返回 `200 OK`）：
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
    "startedAt": "2026-12-24T12:02:00Z",
    "finishedAt": null,
    "reapClean": null,
    "errorCode": null
  }
  ```
- **输出落盘与截断规则**：
  - `stdout` 与 `stderr` 分别写入 `/run/ap-daemon/execs/<execId>/stdout.log` 与 `stderr.log`，各独立上限 **`16 MiB`**。
  - 达到上限时置对应 `Truncated = true`，**持续排空管道直至 EOF**（防止子进程因满管阻塞或意外 `SIGPIPE` 假死），并继续累加 `stdoutBytes`/`stderrBytes`（总产出字节）与固定 `RetainedBytes`（实际留存字节）。
- **结束与进程组清场（`pgreap` 语义）**：
  - 子进程退出、达到 `effectiveDeadlineAt` 或收到 `kill` 后，daemon 对子进程组及脱离进程组的残留后代执行 `SIGTERM`（超时/kill 时）→ 宽限期 → `SIGKILL` 并完整 `wait` 回收（PID 1 回收全部孤儿，参考 `internal/workerbridge/pgreap/pgreap_linux.go`）。
  - 跨 Exec **不承诺保留后台守护进程**；清场确认干净后置 `reapClean: true`，持久化终态至 `meta.json` 并释放 `activeOp`（同时重置 `idleSince`）。
  - **清场失败保护**：若在清场上限（`5s`）内无法确认残留进程已彻底退出，daemon 记录 `reapClean: false`、`errorCode: "REAP_FAILED"` 与已有日志，将自身 `lifecycle` 置为 **`unhealthy`** 并拒绝后续一切新 Exec，交由 CP 回收整台 Sandbox。
- **终态 `status` 枚举**：`running` | `succeeded`（`exitCode == 0` 且 `reapClean == true`）| `failed`（非 0 退出码、被非控制信号杀死、启动失败或 `reapClean == false`）| `timed_out`（达到 `effectiveDeadlineAt`）| `cancelled`（经 `kill` 或沙箱停止终止）。`terminatedBy`：`null` | `"caller_kill"` | `"exec_timeout"` | `"sandbox_deadline"` | `"sandbox_stop"`。

#### `GET /v1/execs/{execId}`

- 查询参数：可选 `waitMs`（`0..30000`，默认 `0`；越界返 `400`）。
- `waitMs > 0` 且当前 `status == "running"` 时，阻塞等待直至进入终态、到达 `waitMs` 或请求取消，返回 `200 OK` 当前 `ExecState`（不重置 `idleSince`）。不存在返回 `404 EXEC_NOT_FOUND`。

#### `POST /v1/execs/{execId}/fence-absent`

CP 超时预算：`5s`。用于 CP 在派发中断（`starting`/`unknown`）后安全判定 `not_started`，**禁止 CP 凭单次 `GET 404` 推断未启动**：

- 短锁内原子判断：
  - 若 `execId` 已存在记录 → 返回 `200 OK` `{ "existed": true, "fenced": false, "exec": <ExecState> }`。
  - 若 `execId` 尚不存在 → 原子持久化拒绝墓碑 `/run/ap-daemon/execs/<execId>.fenced`（任何后续携带同 `execId` 的迟到 `POST /v1/execs` 一律返回 `409 EXEC_FENCED`），返回 `200 OK` `{ "existed": false, "fenced": true, "exec": null }`。

#### `POST /v1/execs/{execId}/kill`

CP 超时预算：`5s`。请求体：`{ "gracePeriodSeconds": 2 }`（`0..10`，默认 `2`）。
- 幂等：若已终态，返回 `200 OK` 当前 `ExecState`；若正在运行，触发进程组终止并返回 `202 Accepted` 当前 `ExecState`。不存在返 `404 EXEC_NOT_FOUND`。

#### `GET /v1/execs/{execId}/logs`

- 查询参数：
  - `stream`：必填，`stdout` | `stderr`
  - `offset`：可选非负整数，默认 `0`
  - `maxBytes`：可选整数 `1..4194304`（上限 4 MiB），默认 `1048576`（1 MiB）
- 成功 `200 OK`：`Content-Type: application/octet-stream`，`Cache-Control: no-store`，附响应头：
  - `X-AP-Stream`: `stdout` | `stderr`
  - `X-AP-Offset`: 起始偏移
  - `X-AP-Next-Offset`: `offset + 返回字节数`
  - `X-AP-Total-Bytes`: 当前已留存总字节数（`retainedBytes`）
  - `X-AP-Emitted-Bytes`: 进程累计产出总字节数（超出留存上限时大于 `X-AP-Total-Bytes`）
  - `X-AP-Truncated`: `true` | `false`
  - `X-AP-EOF`: `true` | `false`（**仅当** Exec 已终态且 `nextOffset == totalBytes` 时为 `true`）
  - `X-AP-Slice-SHA256`: 本次响应体原始字节的小写 64 位 SHA-256
  - `X-AP-Source`: `sandbox`
- 错误：`400`（参数非法）、`404`（`EXEC_NOT_FOUND`）、`416`（`LOG_OFFSET_OUT_OF_RANGE`，当 `offset > totalBytes`）。不重置 `idleSince`。
