# AP Sandbox 公开 HTTP 暂存合同（切片 A · 无网现场）

> **暂存与移交说明（零双份真源）**：本文在切片 A1（[#577](https://github.com/lorelum/agent-platform/issues/577)）冻结切片 A 公开无网 HTTP 合同。按 [契约导航](../README.md) 约定，**A3（[#579](https://github.com/lorelum/agent-platform/issues/579)）、A4（[#582](https://github.com/lorelum/agent-platform/issues/582)）与 A5（[#583](https://github.com/lorelum/agent-platform/issues/583)）的全部路径、操作、Schema、响应头与错误码均已移交正式 [control-plane.yaml](../../http/control-plane.yaml) 并生成 `web/src/api/types.ts`**；本文仅保留跨端点共享语义、规范指纹算法与切片 A 限额摘要（零重复字段定义）。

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
| 生命周期 | `ttlSeconds` | `1800` s | `60` – `28800` s | 部署默认上限 `7200` s；出队固化 `deadlineAt = dequeuedAt + ttlSeconds` |
| 生命周期 | K8s `activeDeadlineSeconds` | `ceil(deadlineAt-now)+60` s | 兜底防线 | 相对 `Pod.Status.StartTime` |
| 生命周期 | 终态元数据保留期 | `24` h | 清理确认后计时 | 活动与未清理义务永不过期 |
| 列表 | `limit` | `20` | `1` – `100` | 先按 `callerId` 过滤再分页 |
| 上传（目录） | 压缩体 / 展开体 / 传输超时 | — | `128 MiB` / `512 MiB` / `300` s | `application/gzip`，空闲读超时 `30s` |
| 上传（目录） | 条目 / 单文件 / 路径 / 深度 | — | `20,000` / `128 MiB` / `1024 B` / `64` | 拒绝越界链接与特殊文件 |
| 上传（单文件） | 体积 / 传输超时 | — | `128 MiB` / `120` s | `application/octet-stream`，空闲读超时 `30s` |
| 导出 | 路径数 / 排除项数 / 超时 | — | `64` / `32` / `300` s | 相对 `/work` 路径；空闲写超时 `30s` |
| 导出 | 展开体 / 压缩流 / 单文件 / 条目 | — | `512 MiB` / `256 MiB` / `128 MiB` / `20,000` | `multipart/mixed` + 末尾 `manifest` + `--<boundary>--` |
| Exec | `argv` / `env` / `stdinBase64` | — | `256` 项(`64 KiB`) / `64` 项(`32 KiB`) / `1 MiB`(解码) | JSON 上限 `2 MiB`；`env` 禁 `AP_*` |
| Exec | `timeoutSeconds` / `kill.gracePeriodSeconds` | `300` s / `2` s | `1` – `25200` s / `0` – `10` s | Exec 部署默认上限 `3600` s，现场取部署与 daemon 上限的较小值；实际截止受 `sandbox.deadlineAt` 截断 |
| Exec | `waitMs`（仅 `GET /execs/{execId}`） | `0` ms | `0` – `30000` ms | 单请求截止，**不改全局 `WriteTimeout`** |
| Exec | 单沙箱最大 Exec 数 | — | `256` | 防内存与磁盘无界增长 |
| 收敛窗口 | 未知状态后台收敛上限 | `30` s | Exec 断连后 `30s`；上传最迟 `min(sandbox.deadlineAt, uploadDeadlineAt + 30s)` | 断流立即核对，有证据立即结束；不缩短 `receiving` 传输窗；`sandbox.deadlineAt` 优先 |
| 日志预算 | `/run/ap-daemon` 卷 / 总日志 / 单流 / 单片 | — | `256 MiB`（`64 MiB` 预留） / `192 MiB` 总预算 / `16 MiB` 单流 / `4 MiB` 单片（默认 `1 MiB`） | 任一上限耗尽仍持续排空管道并置 `truncated: true` |

---

## A3 能力发现、固定模板与沙箱生命周期（已移交正式 OpenAPI）

> **正式真源**：A3（[#579](https://github.com/lorelum/agent-platform/issues/579)）已将下列 6 路径 / 8 操作与全部请求/响应/可空字段/错误码定义移交至 [contracts/http/control-plane.yaml](../../http/control-plane.yaml) 并生成 `web/src/api/types.ts`（零双份真源，此处不再保留重复字段表）：
>
> - `GET /v1/sandbox/capabilities`（`getSandboxCapabilities`）
> - `GET /v1/sandbox/templates`（`listSandboxTemplates`）与 `GET /v1/sandbox/templates/{name}`（`getSandboxTemplate`）
> - `POST /v1/sandboxes`（`createSandbox`）与 `GET /v1/sandboxes`（`listSandboxes`）
> - `GET /v1/sandbox/create-keys/{createKey}`（`getSandboxByCreateKey`）
> - `GET /v1/sandboxes/{sandboxId}`（`getSandbox`）与 `DELETE /v1/sandboxes/{sandboxId}`（`deleteSandbox`）
>
> 固定模板 `@sha256` digest 由 CP 启动配置钉死，**受理与查询零 Registry 访问**；`GET /v1/sandboxes/{sandboxId}` 与 `GET /v1/sandbox/create-keys/{createKey}` **即时返回，不接受 `waitMs`，不续期 `idleTimeout`**。

---

## A4 流式原子上传、上传键查回与稳定导出（已移交正式 OpenAPI）

> **正式真源**：A4（[#582](https://github.com/lorelum/agent-platform/issues/582)）已将下列 3 路径 / 3 操作与全部请求头、响应头、Schema（`SandboxUploadReceipt`、`SandboxExportRequest`、`SandboxExportManifest`）及错误码移交至 [contracts/http/control-plane.yaml](../../http/control-plane.yaml) 并生成 `web/src/api/types.ts`（零双份真源，此处不再保留重复字段定义表）：
>
> - `POST /v1/sandboxes/{sandboxId}/uploads`（`uploadSandboxFiles`）
> - `GET /v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}`（`getSandboxUploadByKey`）
> - `POST /v1/sandboxes/{sandboxId}/exports`（`exportSandboxFiles`）

**跨端点行为与客户端强制核验补充**：
- **后台收敛与重启接管**：正常传输在 SQLite 落 `starting` 但不置 `sandboxes.write_fenced`（同键返 `409 SANDBOX_UPLOAD_IN_PROGRESS`，异键返 `409 SANDBOX_BUSY`）；CP 启动前原子将遗留 `starting` 升为 `unknown` 并置 `writeFenced=true`（接管失败拒启）。失联、写库失败或重启后由 CP 后台协调器按原 K8s Pod UID 独立查 daemon `GET /v1/uploads/{uploadKey}`，仅精确内部 `404 UPLOAD_NOT_FOUND` 才调 `POST /v1/uploads/{uploadKey}/fence-absent` 互斥核验（确认缺失封锁后合成 `status=failed, errorCode=UPLOAD_NOT_RECEIVED`），至迟 `min(sandbox.deadlineAt, uploadDeadlineAt + 30s)` 未决按 `deadline_exceeded` 或 `write_fence_timeout` 回收。
- **客户端导出强制核验判据**：（1）流式将 Part 1 写临时文件并算 SHA-256 与字节数；（2）读完 Part 2 及结束分隔符 `--<boundary>--`，确认 `manifest.complete === true`、`archiveSha256`、`archiveBytes` 与 `entryCount === entries.length` 一致；（3）解包/查验时逐项检查 tar 成员无前导 `/`、无 `..`、无重名、符号链接不越界，且与 `manifest.entries[]`（路径、类型、权限、大小、文件 `sha256`、链接 `linkTarget`）一一匹配；（4）**绝不把 HTTP `200`、EOF 或 `Content-Length` 当作完整交付**，任何核验或写盘失败须删临时文件、**严禁调用 `DELETE`** 并在期限内重试导出。

---

## A5 Exec 同步受理、操作键查回、有界等待与日志流（已移交正式 OpenAPI）

> **正式真源**：A5（[#583](https://github.com/lorelum/agent-platform/issues/583)）已将下列 5 路径 / 5 操作与全部请求体、响应头、Schema（`SandboxExecRequest`、`SandboxExecKillRequest`、`SandboxExecView`、`SandboxExecStatus`、`SandboxExecTerminatedBy`、`SandboxExecLogStream`）及错误码移交至 [contracts/http/control-plane.yaml](../../http/control-plane.yaml) 并生成 `web/src/api/types.ts`（零双份真源，此处不再保留重复字段定义表）：
>
> - `POST /v1/sandboxes/{sandboxId}/execs`（`createSandboxExec`）
> - `GET /v1/sandboxes/{sandboxId}/execs/{execId}`（`getSandboxExec`）
> - `GET /v1/sandboxes/{sandboxId}/exec-keys/{opKey}`（`getSandboxExecByKey`）
> - `POST /v1/sandboxes/{sandboxId}/execs/{execId}/kill`（`killSandboxExec`）
> - `GET /v1/sandboxes/{sandboxId}/execs/{execId}/logs`（`getSandboxExecLogs`）

**跨端点语义与恢复补充**：
- **键优先与受理边界**：Exec **不是持久化命令队列**，CP 不保存原始 `stdin`、敏感 `env`、完整命令或日志正文。在保留期内，命中既有 `(callerId, sandboxId, opKey)` 优先于沙箱状态、`writeFenced` 与能力检查（同指纹返 `200` 原 `ExecView` 不再调用 daemon，异指纹返 `409 SANDBOX_IDEMPOTENCY_CONFLICT`）。与上传共享派发围栏；`BUSY`（`409`）与达单沙箱 256 次上限（`422 SANDBOX_EXEC_LIMIT_REACHED`）回滚占位不留键；`cwd` 缺失保留 `not_started`（`422 SANDBOX_EXEC_CWD_MISSING`）；`execve` 失败带句柄返 `202`（`status: "failed", errorCode: "EXEC_SPAWN_FAILED"`）。
- **模板环境与白名单**：按 `基础固定项（PATH/HOME=/home/sandbox/TMPDIR=/tmp/LANG） → 创建时冻结的合法模板 defaultEnv → 合法请求 env` 顺序合并，禁止覆盖 `HOME`、`TMPDIR` 与 `AP_*`；模板项不混入调用方 `env` 指纹，也不因后续模板更新改变旧现场。
- **后台收敛与无人轮询保结果**：CP 启动前将遗留未确认 `starting` 升为 `unknown` 并置 `writeFenced=true`（不把已确认 `running` 误判为未发起）；未决派发在 `30s` 窗（服从更早 `sandbox.deadlineAt`）内向原 Pod UID 查回并原子 `fence-absent`（仅确认不存在方标 `not_started` 并解封；超时按 `write_fence_timeout` 回收）。已确认未终结轮次即使无人轮询也会后台核对，且空闲回收、`DELETE` 或重启后立即 `DELETE` 在停止 daemon / 删 Pod **之前**有界补查原 daemon 可读结果；临时失联不判 `lost`，仅原 Pod UID 消失且确无终态事实时判 `lost`。
- **有界等待与日志完整性**：`waitMs`（`0..30000`）仅作用于 `GET /execs/{execId}` 单请求截止，不改 CP 全局 `WriteTimeout`；本地等待断开绝不杀远端进程；`waitTimedOut: true` 与远端 `timedOut: true` 分开表达。日志按 `offset` 分片（默认 `1 MiB`、上限 `4 MiB`），客户端须逐片校验 `X-AP-Slice-SHA256` 并在 `X-AP-EOF: true` 时确认读完；`exitCode: 0` 标 `source: "sandbox"`，绝不等于业务判分通过。
