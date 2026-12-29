# AP Sandbox 请求示例与故障恢复

公开字段见 [CP OpenAPI](../../http/control-plane.yaml)，幂等规则见[跨端点语义索引](./slice-a-staging.md)。[CP ↔ daemon 协议](../daemon/v1/protocol.md)仅用于内部协调。地址与凭据均为占位符。

## 凭业务标签找回回答

创建时传入 `"labels":{"project.name":"example","batch":"run:001","review":""}`。断线后用同一 Caller 依次请求：

```http
GET /v1/sandboxes?label=project.name:example&label=batch:run%3A001&label=review:&limit=20 HTTP/1.1
Authorization: Bearer <caller-token>

GET /v1/sandboxes/11111111-1111-4111-8111-111111111111/execs?limit=20 HTTP/1.1
Authorization: Bearer <caller-token>

GET /v1/sandboxes/11111111-1111-4111-8111-111111111111/files?path=outputs%2Fanswer.md HTTP/1.1
Authorization: Bearer <caller-token>
```

标签不唯一，先按 `createKey` 确认现场，再按 `opKey` 找到目标轮次。历史为已保存状态；需要等待时按 `execId` 长轮询。`unknown` 不代表未执行。空文件的 `Content-Length: 0` 和 `X-AP-Content-SHA256: e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855` 都必须核对。下载失败不重派任务、不删除现场。

---

## 对照 1A：无网冷启动、创建丢回执找回、冲突、跨 Caller `404` 与模型能力拒绝

### 1A-1 创建丢回执 → 凭 `createKey` 只读 GET 找回（零 Registry）

```http
POST /v1/sandboxes HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Idempotency-Key: run-01:case-a
Content-Type: application/json

{
  "template": "ubuntu-node-offline",
  "network": "none"
}
```

响应在网络中丢失。客户端**不重发 POST**，凭预留键即时只读查回（无 `waitMs`，省略参数按旧快照默认规约）：

```http
GET /v1/sandbox/create-keys/run-01:case-a HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
```

```http
HTTP/1.1 200 OK
Content-Type: application/json

{
  "createKey": "run-01:case-a",
  "requestFingerprint": "sha256:2e6035c7277bfbaa17f2fdf6fd6e3b44ce1d149f31d63f71c935dc5cc8f44048",
  "sandbox": {
    "id": "11111111-1111-4111-8111-111111111111",
    "createKey": "run-01:case-a",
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
    "labels": {},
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

### 1A-2 同键异参、跨 Caller `404` 优先、过 24h 清理与模型拒绝

- **同 `createKey` 异参**（如 `ttlSeconds` 改为 `3600`）→ `409 SANDBOX_IDEMPOTENCY_CONFLICT`。
- **非法键**（`Idempotency-Key: ..` 或 `.`）→ `400 INVALID_ARGUMENT`。
- **跨 Caller 访问**（`caller-bench-b` 查 `run-01:case-a` 或向 `caller-bench-a` 的 `sandboxId` 发畸形请求）→ 归属校验最优先，与不存在/过 24h 清理返回完全同形的 `404`：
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
  > 过 24h 物理清理后同样返回上述 `404`。客户端**严禁把未命中、过期或未知当作可自动重放依据**；确认新开实验须生成新键。
- **区分准入拒绝与受理后的网关故障**：
  - 部署未启用模型能力时请求 `network: "gateway-only"` → `422 SANDBOX_MODEL_CAPABILITY_DISABLED`。
  - 创建已返回 `202`，准备 Pod 时无法获取网关实例 → 按原创建键查回现场，检查 `terminationReason: "gateway_unavailable"`。登记结果未确认则为 `gateway_registration_unknown`，不重发登记请求。
  - 不自动降级为 `none`。现场 `ready` 也不保证下一次模型调用成功。

---

## 对照 2：同卷原子上传状态机、回执找回、互斥与断流导出判据

### 2-1 首次原子发布至未预建 `/work/workspace`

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

成功返回 `201 Created`（`SandboxUploadReceipt` 完整结构见正式 [control-plane.yaml](../../http/control-plane.yaml)）。

### 2-2 上传正反例矩阵（含在途/失败 GET、回执写失败、断流与换沙箱复用）

| 场景 | 可观察响应与系统行为 |
| --- | --- |
| 换新键向已有 `/work/workspace` 再次目录上传 | daemon 预检拒收 → `409 SANDBOX_UPLOAD_TARGET_EXISTS`（不做目录合并）；该新键落 `failed`，修正后须再换新键 |
| 复用 `up-workspace-01` 改目标或内容摘要 | `409 SANDBOX_IDEMPOTENCY_CONFLICT`（零字节写入） |
| Exec 改写 `/work/workspace` 后丢回执，调 `GET .../upload-keys/up-workspace-01` | 返回 `200 OK` 原 `committed` 回执（不重传、不重扫目录）；同键换另一沙箱 `4444...` 独立受理不冲突 |
| 上传传输进行中调 `GET .../upload-keys/up-big` | 返回 `200 OK` `status: "starting"`；并发同键 `POST` 返 `409 SANDBOX_UPLOAD_IN_PROGRESS`；异键 `POST` 返 `409 SANDBOX_BUSY`（附 `Retry-After`）；CP 重启接管遗留 `starting` 为 `unknown` 并置 `writeFenced: true`，此后新写与导出均返 `409 SANDBOX_WRITE_FENCED` |
| 后台协调核对 `GET /v1/uploads/{key}` 命中精确 `404 UPLOAD_NOT_FOUND` | 调 `POST /v1/uploads/{key}/fence-absent` 确认 `{ existed: false, fenced: true }` 后，CP 合成 `status: "failed"`、`errorCode: "UPLOAD_NOT_RECEIVED"` 并解除 `writeFenced`；GET 返 `200 OK`，同键再 POST 返 `409 SANDBOX_UPLOAD_KEY_FAILED`；旧不支持 A4 的 daemon 路由 `404 NOT_FOUND` 绝不误判为不存在 |
| 并发上传与 Exec 竞态 | 后到者获 `409 SANDBOX_BUSY`（附 `Retry-After`）；CP **不保留该未受理键**，待忙结束可用原键重试 |
| 上传中途客户端断流（TCP 重置/截断） | **不保证客户端收到 `422`**（客户端可能直接见连接复位/EOF）；daemon 中止并清理 `/work/.staging/...`，`/work/workspace` 保持原状（任务绝看不到半份输入）；CP 后台核对后 `GET .../upload-keys/...` 收敛为 `failed`（或超时为 `unknown`） |
| daemon 已 `201` 提交，但 CP 写 SQLite 回执失败或崩溃 | CP 保持 `starting`/`unknown` 与 `writeFenced: true`（**不阻塞显式 `DELETE`**）；CP 后台协调器按原 K8s Pod UID 查 daemon `GET /v1/uploads/{uploadKey}` 补落 `committed` 并解封；无需调用方重试上传 |
| `uploadKey` 处于 `unknown` 且至 `min(sandbox.deadlineAt, uploadDeadlineAt + 30s)` 仍未证实 | 保持 `status: "unknown"`，**绝不解封、绝不覆盖目标**；先达 `sandbox.deadlineAt` 归因 `deadline_exceeded`，否则以 `write_fence_timeout` 回收 |

### 2-3 稳定导出断流反例（绝不把 HTTP `200`/EOF 当完整交付）

```http
POST /v1/sandboxes/11111111-1111-4111-8111-111111111111/exports HTTP/1.1
Host: cp.example.internal
Authorization: Bearer sbx_caller_a_placeholder_token
Content-Type: application/json

{
  "paths": ["workspace/out"],
  "exclude": ["node_modules"],
  "format": "tar+gzip"
}
```

若响应在 Part 1 截断、缺失 Part 2、缺少结束边界 `--<boundary>--`、`manifest.complete !== true`、或 `archiveSha256` / 逐项 `entries[]` 校验不符：

```http
HTTP/1.1 200 OK
Content-Type: multipart/mixed; boundary=ap-export-9a1b2c
X-AP-Export-Format: multipart-tar-gzip-v1
X-AP-Source: sandbox

--ap-export-9a1b2c
Content-Disposition: attachment; name="archive"; filename="export.tar.gz"
Content-Type: application/gzip

<被截断的压缩流，缺少 Part 2 manifest 与 --ap-export-9a1b2c-->
```

**客户端必须**：判定下载失败 → 删除临时文件 → **严禁发送 `DELETE /v1/sandboxes/{id}`** → 在 `deadlineAt` 前重调 `POST /exports`（不重跑已完成的 Exec）。

**导出预检与门禁错误对照（提交 200 头前）**：
- 跨 Caller / 不存在沙箱 → `404 SANDBOX_NOT_FOUND`（优先于 JSON 校验）
- 已终止且处于 24h 保留期 → `410 SANDBOX_CONTENT_UNAVAILABLE`
- 存活但 `writeFenced: true` → `409 SANDBOX_WRITE_FENCED`（不扫描目录）
- 存活沙箱中请求路径缺失 → daemon `404 PATH_NOT_FOUND` → CP `404 SANDBOX_PATH_NOT_FOUND`
- 越界符号链接或特殊文件（FIFO/设备） → daemon `422 SYMLINK_ESCAPES_ROOT` / `UNSUPPORTED_FILE_TYPE` → CP `422 SANDBOX_ARCHIVE_INVALID`
- 体积、单文件或条目超限 → daemon `413 PAYLOAD_TOO_LARGE` → CP `413 SANDBOX_PAYLOAD_TOO_LARGE`

---

## 对照 3：实例 mTLS、K8s UID/IP 复核、版本拒绝与 CP 重启归因

CP 每次重连或重启恢复前，先向 K8s 查原 `podName` 核对 `metadata.uid == podUid` 并取最新 `status.podIP`（不盲信缓存 IP），再带强制头请求 `:4701/v1/ready` 或 `/v1/status`：

- **复用 IP 指向另一实例**：服务端叶证书唯一 URI SAN 不等于 `spiffe://agent-platform/sandbox/instance/1111...` → **TLS 握手直接失败**。
- **同名替代 Pod（UID 不符）**：daemon 比对 Downward API UID 不符，返回统一错误信封：
  ```http
  HTTP/1.1 409 Conflict
  X-AP-Sandbox-Protocol: v1
  X-AP-Sandbox-ID: 11111111-1111-4111-8111-111111111111
  X-AP-Pod-UID: 99999999-9999-4999-8999-999999999999
  Content-Type: application/json

  {
    "code": "POD_UID_MISMATCH",
    "message": "request Pod UID does not match running instance",
    "details": {}
  }
  ```
  CP 绝不发布 `ready`，绝不删异 UID 对象。
- **不兼容协议版本（如 `v2`）**：daemon 返回 `426 Upgrade Required`（`code: "PROTOCOL_VERSION_UNSUPPORTED"`, `details.supportedVersions: ["v1"]`）。
- **CP 重启恢复与容器异常退出**：CP 从受控 Secret 重载双 CA 信任材料并经 K8s 复核原 `podUid`/当前 IP 后接回在线现场，不建第二个 Pod。若期间容器退出（`restartPolicy: Never`），按 kubelet 事实归因（`OOMKilled` → `oom_killed`，不自动重建替身 Pod）。

---

## 对照 4：空闲临界竞态、`idle_fenced` 可查性与离线截止归因

| 场景 | CP → daemon 交互 | 原子结果与后续责任 |
| --- | --- | --- |
| **大上传先拿到活动槽** | CP 旧空闲定时器发 `POST /v1/lifecycle/idle-fence` | daemon 返回统一信封 `409 BUSY`（`details.activeOp` 为该上传）；CP **禁止删 Pod**，上传继续（仍受 `deadlineAt` 约束） |
| **未封锁尝试绕开停止** | CP 误发 `POST /v1/lifecycle/stop` (`reason: "reclaim_idle_fenced"`) | daemon 仍处于 `running`，返回 `409 NOT_IDLE_FENCED`，拒绝绕开空闲封锁 |
| **空闲先赢（只读 GET 不续命）** | `POST /v1/lifecycle/idle-fence` | daemon 返回 `200 OK` `{ "fenced": true, "reason": "idle_timeout", ... }`，保持存活可查询直至显式 `stop` 或 `deadlineAt`；后续新写/Exec 返 `409 IDLE_FENCED`；CP 确认封锁后按 `idle_timeout` 回收 |
| **封锁请求超时或断连** | `POST /v1/lifecycle/idle-fence` 无响应 | **不视为封锁成功，也不视为现场丢失**；CP 重查 K8s Pod 状态及 daemon `GET /v1/status` 核对是否已 `idle_fenced` |
| **CP 离线跨越 `deadlineAt`（正常到期）** | 12:28 CP 离线；12:30:01 daemon 本地到期自停退出码 `124`；12:35 CP 恢复 | kubelet 报 `ExitCode=124`（非 `OOMKilled`）→ CP 归因 `deadline_exceeded`，按原 UID 删 Pod → 删 Secret → 仅释放一次槽位 |
| **CP 离线期间先 OOM 后跨越 `deadlineAt`** | 12:10 容器被 OOM 杀死（`Terminated.Reason=OOMKilled`，`FinishedAt=12:10:00Z`）；12:35 CP 恢复（此时 `now >= deadlineAt`） | **严禁用恢复时 `now >= deadlineAt` 覆盖先前 OOM**：CP 按归因优先级记录 `terminationReason: "oom_killed"` 并按原 UID 回收 |

---

## 对照 5A：Exec 丢回执（不可重读 `stdin`）、崩溃收敛与快速退出保护

### 5A-1 提交后丢回执 → 仅凭 `opKey` GET 查回（不重输 `stdin`）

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

客户端未收到 `202` 即退出（管道 `stdin` 消失）。恢复后调 `GET /v1/sandboxes/1111.../exec-keys/step-eval-01`（即时只读，无 `waitMs`）取得原 `execId` 与当前状态（`starting`/`running`/终态），随后可持 `execId` 调 `GET .../execs/{execId}?waitMs=15000` 等待，或调 `GET .../execs/{execId}/logs?stream=stdout&offset=0` 逐片校验 `X-AP-Slice-SHA256` 拉日志。

### 5A-2 派发异常、写封锁、快速退出与并发权限冲突

| 场景 | CP 与 daemon 协作及最终收敛 |
| --- | --- |
| **CP 落 `starting` 后下发前崩溃** | CP 恢复见 `starting` + `writeFenced: true`（新写返 `409 SANDBOX_WRITE_FENCED`，**`DELETE` 仍放行**）；后台调 `POST /v1/execs/{execId}/fence-absent` → daemon 内存加围栏并返回 `{ existed: false, fenced: true }` → CP 标 `not_started` 并解封（不凭单次 GET 404 误判） |
| **daemon 已 claim/启动但响应丢失** | 后台调 `fence-absent` 返回 `{ existed: true, exec: {...} }`（可为 `starting`/`running`/终态）；CP 单调更新同步状态，绝不双启，绝不在替身 Pod 重放 |
| **快速退出早于 `POST /v1/execs` 回执写库** | `GET` 已把 SQLite 推进到 `succeeded`；迟到的 `202 running` 回执执行 `WHERE status = 'starting'` 条件更新被忽略，**绝不覆盖终态** |
| **daemon 不可达超 `30s` 收敛窗（Pod 未确认消失）** | 失联不直接标 `lost`；超 `30s` 保持 `status: "unknown"`，沙箱转 `terminating (write_fence_timeout)` 回收 |
| **K8s 确认原 Pod 终止/消失** | Exec 收敛为 `lost`，沙箱归因 `pod_lost`/`oom_killed`/`deadline_exceeded`，绝不在新 Pod 重放 |
| **同 `opKey` 仅改 `injectGateway: true`** | 命中同键异指纹，返 `409 SANDBOX_IDEMPOTENCY_CONFLICT`（即使沙箱已封锁或已终止）；换另一沙箱使用 `step-eval-01` 独立受理 |
| **模板默认 env 与请求 env 合并** | 按 `基础 PATH/HOME/TMPDIR/LANG → 实例冻结模板 defaultEnv → 合法请求 env` 合并，模板项不进入指纹且不受后续模板更新影响；请求或模板覆盖 `HOME`、`TMPDIR` 或 `AP_*` 均返 `400 INVALID_ARGUMENT` |

---

## 对照 8A：Secret / Pod 创建期间取消、迟到创建与未写回 UID 前重启

CP 单写者串行推进同一沙箱的外部创建与补偿；每次创建前先落稳定对象名（`sbx-<sandboxId>`）、归属标签与外部操作状态（`never_started` / `unknown` / `succeeded` / `rejected`），不跨网络持事务：

| 竞态场景 | 顺序与必须观察到的结果 |
| --- | --- |
| **Secret 创建阻塞时客户端 `DELETE`** | `DELETE` 立即落停止意图返 `202 terminating (cancelled_during_provisioning)` → Secret 迟到返回成功 → 单写者复核停止意图，**不建 Pod、绝不 `ready`**，按 `secret_uid` 删除 Secret → 确认消失 → 仅释放一次槽位 → `terminated (cancelled_during_provisioning)` |
| **Pod 创建阻塞时客户端 `DELETE`** | `DELETE` 返 `202 terminating (cancelled_during_provisioning)` → Pod 迟到返回成功 → 单写者复核停止意图，**绝不 `ready`、绝不接 Exec**，按 `pod_uid` 条件删 Pod → 确认消失 → 删 Secret → 仅释放一次槽位 → `terminated` |
| **Pod 创建成功、写回 `pod_uid` 前 CP 重启** | CP 恢复见 `pod_op=unknown`，**绝不凭单次 `NotFound` 认定无迟到对象或再建第二个 Pod**；按稳定名与归属标签查 K8s 核对，取真实 `pod_uid` 后按停止意图以 `Preconditions{UID: &podUid}` 回收；**遇同名但标签/UID 不符对象绝不删除、绝不接管**；超自动收敛窗仍未决保持未释放并暴露人工处置记录，确认后预算仅释放一次 |
