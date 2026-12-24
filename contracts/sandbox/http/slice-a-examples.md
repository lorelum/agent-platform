# AP Sandbox 切片 A 正反例与故障收敛样例

本文为 [切片 A 公开 HTTP 暂存合同](./slice-a-staging.md) 与 [CP ↔ daemon 协议 v1](../daemon/v1/protocol.md) 的配套可互通样例，逐条对照 [总体设计 #576](https://github.com/lorelum/agent-platform/issues/576) §4.3 的 **`1A`、`2`、`3`、`4`、`5A`、`8A`** 反例及 [#577](https://github.com/lorelum/agent-platform/issues/577) 全部合同验收项。所有域名、地址、凭据与摘要均为标准占位符。

---

## 对照 1A：无网冷启动、创建丢回执找回、同键冲突、跨 Caller 隐藏与模型能力拒绝

### 1A-1 正常创建入队与丢回执后仅凭 `createKey` GET 找回

客户端先生成并保存 `createKey = "run-01:case-a"`，发起创建（响应在网络中丢失）：

```http
POST /v1/sandboxes HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Idempotency-Key: run-01:case-a
Content-Type: application/json

{
  "template": "ubuntu-node-offline",
  "resourceProfile": "standard",
  "network": "none",
  "idleTimeoutSeconds": 300,
  "ttlSeconds": 1800
}
```

客户端未收到 `202` 响应，**不重发 POST**，直接凭原 `createKey` 走只读 GET 找回（即时返回，无 `waitMs`，零 Registry 调用）：

```http
GET /v1/sandboxes/by-create-key/run-01:case-a HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
```

```http
HTTP/1.1 200 OK
Content-Type: application/json

{
  "createKey": "run-01:case-a",
  "requestFingerprint": "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "sandbox": {
    "id": "11111111-1111-4111-8111-111111111111",
    "createKey": "run-01:case-a",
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
    "labels": {},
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
}
```

> 即使其间 CP 配置将 `ubuntu-node-offline` 指向了新的 digest，上述查回与同参重试均返回受理时冻结的原 `templateSnapshot` 与原 `sandbox.id`。

### 1A-2 同 `createKey` 异参冲突（`409`）

复用 `Idempotency-Key: run-01:case-a` 但将 `ttlSeconds` 改为 `3600`：

```http
HTTP/1.1 409 Conflict
Content-Type: application/json

{
  "error": {
    "code": "SANDBOX_IDEMPOTENCY_CONFLICT",
    "message": "Idempotency-Key was already used with different request parameters",
    "status": 409,
    "traceId": "tr_01J0000000000000000000001"
  }
}
```

### 1A-3 跨 Caller 查回与不存在完全同形（`404` 隐藏存在性）

`caller-bench-b` 尝试凭 `caller-bench-a` 的 `createKey` 或 `sandboxId` 查询（响应与彻底不存在的键完全一致）：

```http
GET /v1/sandboxes/by-create-key/run-01:case-a HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_b_placeholder_token
```

```http
HTTP/1.1 404 Not Found
Content-Type: application/json

{
  "error": {
    "code": "SANDBOX_NOT_FOUND",
    "message": "sandbox not found",
    "status": 404,
    "traceId": "tr_01J0000000000000000000002"
  }
}
```

- 超过 24 小时保留期并物理清理后，原 `caller-bench-a` 再调 `GET /v1/sandboxes/by-create-key/run-01:case-a` 同样返回上述 `404 SANDBOX_NOT_FOUND`。**客户端不得据此断定从未创建并自动重发旧键**；确认需要新实验时必须生成新键。

### 1A-4 切片 A 无网拒绝模型能力 vs 切片 B 网关故障（语义严格区分）

- **切片 A（1A：未开放模型能力）**：请求 `network: "gateway-only"`：
  ```http
  HTTP/1.1 422 Unprocessable Entity
  Content-Type: application/json

  {
    "error": {
      "code": "SANDBOX_MODEL_CAPABILITY_DISABLED",
      "message": "model gateway network mode is not enabled",
      "status": 422,
      "traceId": "tr_01J0000000000000000000003"
    }
  }
  ```
- **对比切片 B（1B：已开启模型能力但网关 `:8082` 不可达，本切片不发射）**：
  ```http
  HTTP/1.1 503 Service Unavailable
  Content-Type: application/json

  {
    "error": {
      "code": "SANDBOX_GATEWAY_UNAVAILABLE",
      "message": "execution gateway is currently unavailable",
      "status": 503,
      "traceId": "tr_01J0000000000000000000004"
    }
  }
  ```
  两种情形均**绝不静默降级为 `network: "none"`**，也绝不启动未授权 Pod。

---

## 对照 2：同卷原子上传、目标冲突、丢回执查回、并发互斥与断流导出判据

### 2-1 首次原子发布至未预建的 `/work/workspace`

```http
POST /v1/sandboxes/11111111-1111-4111-8111-111111111111/uploads HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Idempotency-Key: up-workspace-01
X-AP-Upload-Mode: directory
X-AP-Upload-Target: /work/workspace
X-AP-Content-SHA256: 4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a
Content-Type: application/gzip

<tar.gz 二进制流>
```

```http
HTTP/1.1 201 Created
Content-Type: application/json

{
  "sandboxId": "11111111-1111-4111-8111-111111111111",
  "uploadKey": "up-workspace-01",
  "requestFingerprint": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "mode": "directory",
  "target": "/work/workspace",
  "contentSha256": "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a",
  "status": "committed",
  "source": "sandbox",
  "compressedBytes": 8192,
  "uncompressedBytes": 32768,
  "entryCount": 14,
  "committedAt": "2026-12-24T12:01:00Z",
  "errorCode": null,
  "contentAvailable": true
}
```

### 2-2 目标已存在拒绝、同键改目标冲突、丢回执查回与换沙箱复用

1. **换新键向已有 `/work/workspace` 再次目录上传** → `409 SANDBOX_UPLOAD_TARGET_EXISTS`（不做目录合并或覆盖）。
2. **复用 `up-workspace-01` 但把 `X-AP-Upload-Target` 改为 `/work/inputs/pack` 或改动内容摘要** → `409 SANDBOX_IDEMPOTENCY_CONFLICT`（不写任何字节）。
3. **后续 Exec 修改了 `/work/workspace` 文件，且客户端丢失初次上传回执** → 仅凭原键查回仍得最初提交回执（不重传、不重新扫描目录）：
   ```http
   GET /v1/sandboxes/11111111-1111-4111-8111-111111111111/uploads/by-key/up-workspace-01 HTTP/1.1
   Host: cp.example.internal
   Authorization: Bearer sbx_caller_a_placeholder_token
   ```
   返回 `200 OK` 原 `UploadReceipt`（`committedAt: "2026-12-24T12:01:00Z"`, `entryCount: 14`）。
4. **换另一台沙箱 `44444444-4444-4444-8444-444444444444` 使用相同 `Idempotency-Key: up-workspace-01`** → 作用域为 `(callerId, sandboxId, uploadKey)`，完全独立受理并独立查回，不与第一台冲突。
5. **上传中途客户端断流（压缩流截断或摘要不符）** → daemon 校验 SHA-256 失败，清理 `/work/.staging/...`，返回 `422 SANDBOX_DIGEST_MISMATCH`，`/work/workspace` 仍不存在，任务绝不会看到半份输入。
6. **并发上传与 Exec 竞态** → daemon 单活动锁被先到者占用，后到者立即收到 `409 SANDBOX_BUSY`（附 `Retry-After: 1`），不排第二层队列。

### 2-3 稳定导出断流反例（绝不把 HTTP `200` / EOF 当完整交付）

客户端发起导出：

```http
POST /v1/sandboxes/11111111-1111-4111-8111-111111111111/exports HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Content-Type: application/json

{
  "paths": ["/work/workspace/out"],
  "format": "tar+gzip"
}
```

正常响应包含两段 `multipart/mixed`（Part 1 `archive` + Part 2 `manifest` 含 `complete: true` 与 `archiveSha256`）。若传输在 Part 1 末尾断开、缺少 Part 2、Part 2 截断、或 `manifest.complete === false`：

```http
HTTP/1.1 200 OK
Content-Type: multipart/mixed; boundary=ap-export-9a1b2c
X-AP-Export-Format: multipart-tar-gzip-v1
X-AP-Source: sandbox

--ap-export-9a1b2c
Content-Disposition: attachment; name="archive"; filename="export.tar.gz"
Content-Type: application/gzip

<被截断的压缩字节...>
<连接 EOF，无 Part 2 manifest>
```

**客户端强制处理**：判定本次下载**不完整失败** → 删除本地临时文件 → **严禁发送 `DELETE /v1/sandboxes/{id}`** → 在 `deadlineAt` 前再次调用 `POST /exports` 重试下载（不重跑已执行的 Exec）。

---

## 对照 3：实例 mTLS、Pod UID 核对、协议版本不兼容与 CP 重启恢复

### 3-1 同名替代 Pod（UID 不符）或复用 IP 被双向拒绝

CP 持有原实例 `(sandboxId=1111..., podUid=2222...)`，拨号目标 Pod 时发送：

```http
GET /v1/ready HTTP/1.1
Host: 11111111-1111-4111-8111-111111111111.sandbox.ap.internal:4701
X-AP-Sandbox-Protocol: v1
X-AP-Sandbox-ID: 11111111-1111-4111-8111-111111111111
X-AP-Pod-UID: 22222222-2222-4222-8222-222222222222
```

- **情形 A（复用 IP 指向另一实例）**：服务端叶证书的唯一 URI SAN 不是 `spiffe://agent-platform/sandbox/instance/1111...` → **TLS 握手阶段直接失败**，绝不发 HTTP 请求。
- **情形 B（同名不同 Pod UID，如 `9999...`）**：daemon 比对 Downward API UID 不符，拒绝并返回：
  ```http
  HTTP/1.1 409 Conflict
  X-AP-Sandbox-Protocol: v1
  X-AP-Sandbox-ID: 11111111-1111-4111-8111-111111111111
  X-AP-Pod-UID: 99999999-9999-4999-8999-999999999999
  Content-Type: application/json

  {
    "code": "POD_UID_MISMATCH",
    "message": "request Pod UID does not match running instance"
  }
  ```
  CP **绝不将该沙箱发布为 `ready`**，也绝不按错误 UID 删除对象。
- **情形 C（协议版本不兼容，如发送 `X-AP-Sandbox-Protocol: v2`）**：daemon 返回 `426 Upgrade Required`：
  ```json
  {
    "code": "PROTOCOL_VERSION_UNSUPPORTED",
    "message": "unsupported sandbox daemon protocol version",
    "details": {
      "supportedVersions": ["v1"]
    }
  }
  ```
- **情形 D（CP 重启恢复与容器异常退出）**：
  - CP 重启后从受控 Secret 重载 Server Signing CA 与 CP Client Leaf，从 SQLite 读取原 `(sandboxId, podUid, podIP)`，调 `GET /v1/status` 验过证书、UID 与版本后直接接回原现场，不建第二个 Pod。
  - 若期间容器 OOM 或异常退出（`restartPolicy: Never`），CP 经 kubelet 观测终态，标记 `state: "terminating"` → `terminated`，保留 `terminationReason: "oom_killed"` 或 `"pod_lost"`，**绝不自动创建替身 Pod**。

---

## 对照 4：空闲临界竞态与 CP 离线跨绝对截止

### 4-1 临界点大上传先赢 vs 空闲先赢（daemon 原子仲裁）

| 场景 | CP → daemon 调用 | daemon 原子判定与返回 | CP 后续动作 |
| --- | --- | --- | --- |
| **大上传先拿到活动槽** | CP 旧空闲定时器触发 `POST /v1/lifecycle/idle-fence` | 锁内见 `activeOp = { kind: "upload", id: "up-big" }` → 返回 **`409 BUSY`** `{ "code": "BUSY", "details": { "activeOp": {...} } }` | **禁止删除 Pod**；上传正常继续（但仍受绝对 `deadlineAt` 约束） |
| **只读 GET 轮询不续命** | 客户端在空闲期持续调 `GET /v1/sandboxes/{id}` 与 `GET /v1/execs/{execId}` | `idleSince` 未重置；到达 `idleTimeout` 后 `POST /v1/lifecycle/idle-fence` 返回 **`200 OK`** `{ "fenced": true, "reason": "idle_timeout", "fencedAt": "..." }` | 确认封锁成功后转 `terminating (idle_timeout)` 并按原 UID 删 Pod；后续迟到上传/Exec 收到 `409 IDLE_FENCED` |
| **封锁请求超时/断连** | CP 调 `POST /v1/lifecycle/idle-fence` 超时 | 无回执 | **不得视为空闲封锁成功**，不得凭旧时间戳盲删 Pod；下一轮调 `GET /v1/status` 核对是否已 `idle_fenced` |

### 4-2 CP 离线跨越绝对 `deadlineAt`

- 出队时固化 `deadlineAt = 2026-12-24T12:30:01Z` 并写入 Pod 启动配置；同时 Pod 带 `activeDeadlineSeconds` 兜底。
- 12:28 CP 离线；12:30:01 正常 daemon 本地定时器触发：中止在途上传/导出/Exec 并清场，置 `lifecycle: "deadline_expired"`，写关闭记录并以退出码 `124` 退出（`restartPolicy: Never`）。
- 12:35 CP 恢复：观测到 Pod 已终止且 `now >= deadlineAt`，记录 `terminationReason: "deadline_exceeded"`，按原 UID 删除 Pod → 确认消失 → 删 Secret → 仅释放一次算力槽位 → `state: "terminated"`。

---

## 对照 5A：Exec 丢回执（不可重读 `stdin`）、下发前后 CP 崩溃与写封锁收敛

### 5A-1 派发后响应丢失：仅凭 `opKey` GET 查回 `execId`（无需重输 `stdin`）

客户端从管道读取一次性 `stdin`，先本地落键 `opKey = "step-eval-01"` 后提交：

```http
POST /v1/sandboxes/11111111-1111-4111-8111-111111111111/execs HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Idempotency-Key: step-eval-01
Content-Type: application/json

{
  "argv": ["python3", "run.py"],
  "cwd": "/work/workspace",
  "stdinBase64": "aGVsbG8gd29ybGQK",
  "timeoutSeconds": 300,
  "injectGateway": false
}
```

客户端未收到 `202` 即退出（管道 `stdin` 已不可恢复）。恢复后仅凭 `(sandboxId, opKey)` 走只读 GET：

```http
GET /v1/sandboxes/11111111-1111-4111-8111-111111111111/execs/by-key/step-eval-01 HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
```

```http
HTTP/1.1 200 OK
Content-Type: application/json

{
  "execId": "33333333-3333-4333-8333-333333333333",
  "sandboxId": "11111111-1111-4111-8111-111111111111",
  "opKey": "step-eval-01",
  "requestFingerprint": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
  "cwd": "/work/workspace",
  "timeoutSeconds": 300,
  "injectGateway": false,
  "status": "running",
  "source": "sandbox",
  "exitCode": null,
  "signal": null,
  "timedOut": false,
  "terminatedBy": null,
  "stdoutBytes": 64,
  "stdoutRetainedBytes": 64,
  "stdoutTruncated": false,
  "stderrBytes": 0,
  "stderrRetainedBytes": 0,
  "stderrTruncated": false,
  "reapClean": null,
  "createdAt": "2026-12-24T12:02:00Z",
  "startedAt": "2026-12-24T12:02:00Z",
  "finishedAt": null,
  "errorCode": null,
  "contentAvailable": true,
  "waitTimedOut": false
}
```

随后客户端可持 `execId` 调 `GET /v1/sandboxes/1111.../execs/3333...?waitMs=15000` 做有界等待，并调 `GET /v1/sandboxes/1111.../execs/3333.../logs?stream=stdout&offset=0&maxBytes=1048576` 按 `X-AP-Slice-SHA256` 校验分段读取日志。

### 5A-2 下发前/中 CP 崩溃与写封锁收敛矩阵

| 崩溃时点 | CP 恢复初态 | 期间新写/新 Exec 行为 | CP 向原 Pod UID 的核对动作 | 最终收敛状态 |
| --- | --- | --- | --- | --- |
| **CP 落 `starting` 后尚未发出请求即崩溃** | `status: "starting"`, `sandbox.writeFenced: true` | 均返回 `409 SANDBOX_WRITE_FENCED` | 调 `POST /v1/execs/{execId}/fence-absent` → daemon 原子写缺失墓碑并返回 `{ existed: false, fenced: true }` | Exec 标 `not_started`，解除 `writeFenced`；客户端可显式换新键重提（**不会因单次 GET 404 误判**） |
| **daemon 已启动但响应丢失时 CP 崩溃** | `status: "starting"`, `sandbox.writeFenced: true` | 均返回 `409 SANDBOX_WRITE_FENCED` | 调 `POST /v1/execs/{execId}/fence-absent` → daemon 返回 `{ existed: true, exec: {...} }` | Exec 同步为真实 `running`/终态，绝不双启，绝不在新 Pod 重放 |
| **daemon 不可达超过 `30s` 收敛窗** | `status: "unknown"`, `sandbox.writeFenced: true` | 均返回 `409 SANDBOX_WRITE_FENCED` | 超时无法证实且 Pod 未确认丢失 | Exec 保持 `unknown`，沙箱转 `terminating (write_fence_timeout)` 回收，不无限占槽 |
| **核对时发现原 Pod 已丢失** | `status: "lost"` | 返回 `410 SANDBOX_LOST` | kubelet 确认 Pod 退出/消失 | Exec 标 `lost`，沙箱 `terminated (pod_lost)`，绝不自动在替身 Pod 重放 |

### 5A-3 同 `opKey` 切换权限开关（`injectGateway`）与换沙箱复用

- 在同一沙箱复用 `Idempotency-Key: step-eval-01` 但把 `injectGateway` 从 `false` 改为 `true` → 先于能力检查命中指纹差异，返回 **`409 SANDBOX_IDEMPOTENCY_CONFLICT`**，不泄露任何令牌、不启动进程。
- 在另一台沙箱 `44444444-4444-4444-8444-444444444444` 使用 `Idempotency-Key: step-eval-01` → 独立作用域，正常受理。

---

## 对照 8A：Secret / Pod 创建期间取消、迟到创建与未写回 UID 前 CP 重启

CP 对同一沙箱采用单写者串行推进外部创建与补偿；每次外部创建前在 SQLite 持久化稳定对象名（如 `sbx-<sandboxId>`）及意图状态（`never_started` | `unknown` | `succeeded` | `rejected`），绝不跨网络持事务。

| 竞态场景 | 发生顺序 | 必须观察到的状态与回收责任 |
| --- | --- | --- |
| **Secret 创建阻塞期间客户端 `DELETE`** | 1. CP 落 `secret_op=unknown` 并调 K8s Create Secret（阻塞）<br>2. 客户端发 `DELETE` → CP 立刻落停止意图并返 `202 terminating (cancelled_during_provisioning)`<br>3. Create Secret 迟到返回成功 | 单写者返回后复核停止意图，**不建 Pod、绝不发布 `ready`**；记录 `secret_uid` 后按 UID 条件删除 Secret → 确认消失 → 仅释放一次预算 → `terminated (cancelled_during_provisioning)` |
| **Pod 创建阻塞期间客户端 `DELETE`** | 1. CP 落 `pod_op=unknown` 并调 K8s Create Pod（阻塞）<br>2. 客户端发 `DELETE` → `202 terminating (cancelled_during_provisioning)`<br>3. Create Pod 迟到返回成功 | 单写者返回后复核停止意图，**绝不进入 `ready`、绝不接受新 Exec**；记录 `pod_uid` 后按 UID 条件删除 Pod → 确认 Pod 消失 → 按 UID 删除 Secret → 仅释放一次预算 → `terminated` |
| **Pod 创建成功但写回 `pod_uid` 前 CP 重启** | 1. CP 落 `pod_op=unknown`、稳定名 `sbx-<id>` 与归属标签 `ap.sandbox/id=<id>`<br>2. K8s 创建 Pod 成功但 CP 写回前崩溃<br>3. CP 重启恢复 | CP 绝不凭单次 `NotFound` 宣称无迟到对象或盲目再建第二个 Pod；按稳定名与归属标签查询 K8s 核对对象，取得真实 `pod_uid` 后决定继续就绪或按停止意图以 `Preconditions{UID: &podUid}` 回收；**遇同名但标签/UID 不符的对象绝不删除、绝不接管**；超出自动收敛窗口仍未决的项保持未释放状态并暴露巡检/人工处置记录，确认清理后预算仅释放一次 |
