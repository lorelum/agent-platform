# AP Sandbox 自托管部署与公开 HTTP 接入指南

> **服务定位**：AgentPlatform（AP）是面向自托管场景的开源 Agent 云端运行平台，**不提供公共托管实例、账号、算力或模型额度**。部署者自行部署、配置并向调用方签发受限 Caller 凭据；外部程序唯一的编程入口为控制面公开 HTTP API（真源见 [contracts/http/control-plane.yaml](../../contracts/http/control-plane.yaml)）。AP 仓库不发布面向用户的 Sandbox CLI、SDK、Skill、MCP Server 或业务评测编排器。

相关文档与真源：

- 公开 HTTP 契约真源：[control-plane.yaml](../../contracts/http/control-plane.yaml)（跨端点语义与限额索引见 [slice-a-staging.md](../../contracts/sandbox/http/slice-a-staging.md)，正反例见 [slice-a-examples.md](../../contracts/sandbox/http/slice-a-examples.md)）
- 执行域清单、证书引导与现场核验脚本：[deploy/self-hosted/sandbox/README.md](../../deploy/self-hosted/sandbox/README.md)
- 平台运维总入口：[ops-runbook.md](ops-runbook.md)
- 架构与信任边界决策：[ADR 0038](../adr/0038-ephemeral-sandbox-domain.md)

网络默认关闭。`gateway-only` 提供受限模型访问；`internet` 允许受控公网出站；`internet-gateway` 同时需要两项授权。配置与连通性验证见[执行域部署说明](../../deploy/self-hosted/sandbox/README.md)。

使用 `GET /v1/sandboxes?state=ready&limit=20` 查询当前 Caller 的就绪现场。省略 `state` 可查询其他状态；`limit` 默认 20、最大 100，使用 `cursor` 翻页。`ready` 表示现场就绪，不表示命令正在运行或模型授权有效。

---

## 一、部署者指南

### 1. Kubernetes 与节点前置条件

| 维度 | 要求与说明 |
| --- | --- |
| **架构与运行时** | 执行节点须为 `linux/amd64`，API Server、kubelet 与容器运行时原生支持只读 `ImageVolume` 且挂载不含 `noexec`。无运行时 `initContainer` 回退。 |
| **安全基线** | 执行命名空间固定为 `ap-sandbox`（不可经环境变量改名），启用 PSA `restricted`。Pod 强制 `restartPolicy: Never`、非 root 数字 UID/GID、`fsGroup`、`readOnlyRootFilesystem: true`、`capabilities.drop: ["ALL"]`、`automountServiceAccountToken: false`。 |
| **单 Pod 进程上限** | Kubernetes `ResourceQuota` 不限制单 Pod 进程数；生产/共享执行节点应在 kubelet 配置显式 `podPidsLimit`（例如 `512`–`2048`），防止失控派生进程耗尽宿主机 PID 表。 |
| **执行域隔离与 CNI** | 集群 CNI 必须实际执行 Kubernetes `NetworkPolicy`（默认双向拒绝，仅放行 CP 命名空间中匹配 `app.kubernetes.io/name=control-plane` 标签的 Pod 访问 Sandbox TCP `4701`）。 |
| **镜像拉取排障（按需）** | AP 不要求为公开镜像统一配置拉取凭据。若节点拉取返回 403，先检查该集群的运行时、镜像代理和仓库授权。确需认证时按本集群规范使用 `imagePullSecrets`，无需开启 Pod 的 ServiceAccount Token 自动挂载。 |

> **信任边界提示**：单容器非 root `ap-sandbox-daemon`（PID 1）与被执行命令同 UID，所有命令退出码、日志与导出文件均标注 `source: "sandbox"`，适用于受控内网回归与可信研发负载，**不作为隔离恶意第三方多租户代码的防篡改审计边界**。

### 2. 部署执行域与 `ImageVolume` 前置探针

执行域清单独立于控制面主 Kustomize，避免命名空间改写冲突：

1. **部署执行域**：
   - CP 运行在默认 `agent-platform` 命名空间：`kubectl apply -k deploy/self-hosted/sandbox`
   - CP 运行在自定义命名空间（例如 `custom-cp`）：参考 `deploy/self-hosted/sandbox/overlays/custom-cp-namespace-example`，**同步修改 `RoleBinding` 主体命名空间与 `NetworkPolicy` 的 `namespaceSelector`**。
2. **先做 `ImageVolume` 真执行探针**：直接按 [deploy/self-hosted/sandbox/README.md](../../deploy/self-hosted/sandbox/README.md#2-目标节点-imagevolume-真实执行前置探针待目标集群联验) 创建 PSA `restricted` 探针 Pod，直接执行 `/opt/ap/ap-sandbox-daemon --version`（不经 `/bin/sh`，不以 `test -x` 代替内核 `execve`），确认退出码 `0` 且挂载选项只读无 `noexec`。若目标集群不支持可执行 `ImageVolume`，应停止启用 Sandbox，不擅自加特权或改运行时降级。
3. **验证真实 CNI 正反隔离**：分别以已确认真实监听的数值 IP（DNS `:53`、K8s API `:443`、CP、网关或受控对照端口、公网端口）做正反探测，确认非沙箱对照 Pod 可通而 `ap-sandbox` 内 Pod 全部被 Egress 策略阻断；并从非授权命名空间及 CP 命名空间内无 `app.kubernetes.io/name=control-plane` 标签的 Pod 探测运行中沙箱 `:4701`，确认被 Ingress 策略阻断。

### 3. 双 CA 引导、模板与 Caller 配置

1. **独立双 CA 引导**（独立于常驻 Worker Bridge 的 `paseo-*` 证书）：
   按 [deploy/self-hosted/sandbox/README.md#3-独立-sandbox-证书引导恢复与轮换](../../deploy/self-hosted/sandbox/README.md#3-独立-sandbox-证书引导恢复与轮换) 在私有临时目录运行 `deploy/self-hosted/sandbox/bootstrap-sandbox-certs.sh --cp-namespace <cp-ns> "$WORKDIR/certs"` 生成 `sandbox-server-ca` 与 `sandbox-cp-client` 两个独立 Secret，并通过 `kubectl create -f` 写入 CP 命名空间（严禁用 `kubectl apply -f` 覆盖已有 CA，完成后立即清理临时目录）。CP 所在命名空间的 `ServiceAccount` 须对这两个 Secret 具备 `get` 权限（CP 自身启动另需在其所属命名空间具备常规 `secrets` `list` 权限）。
2. **固定 digest 模板与统一 daemon**：
   不再通过环境变量注入模板；CP 支持空库冷启动。管理员启动后通过下方在线管理接口登记唯一 `ap-sandbox-daemon` 镜像与 `linux/amd64` 模板（均须为规范 `repository@sha256:<64-lower-hex>`，不含 tag，例如 Docker Hub 官方镜像使用 `index.docker.io/library/<repo>@sha256:...`），显式指定非 root `uid` / `gid`。`defaultWorkdir` 省略时默认为 `/work`（支持无项目直接执行 Exec，且不阻碍随后向 `/work/workspace` 首次原子目录上传）；项目型模板可显式指定 `/work/workspace` 或其规范子路径。模板镜像无需预装任何 AP 程序。未登记统一 daemon 前，普通模板列表、详情与新创建均返回 `503 SANDBOX_UNAVAILABLE`；仅当已登记统一 daemon 且无启用模板时列表返回 `200 {"items":[]}`。
3. **Caller 凭据与无损轮换**：
   - `CONTROL_PLANE_SANDBOX_CALLERS_JSON` 仅供首次启用时从集群 Secret 一次性导入。未设置或 `[]` 可从零 Caller 启动。后续使用下方管理 API。
4. **启用与关闭**：
   - 启用：`CONTROL_PLANE_SANDBOX_ENABLED=true`（不依赖模型网关，无网关即可冷启动）。按节点可用 CPU/内存 Request 余量合理设置 `CONTROL_PLANE_SANDBOX_GLOBAL_MAX_ACTIVE` 与 `CONTROL_PLANE_SANDBOX_GLOBAL_MAX_QUEUED`（`standard` 档默认单实例请求 `1000m` CPU / `2048Mi` 内存）。
   - 可选网络能力（默认均关闭）：模型网关能力由 `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP` 与 Caller `gateway` 控制；受控公网出站由 `CONTROL_PLANE_SANDBOX_INTERNET_ENABLED=true` 与 Caller `allowInternet: true` 独立控制（须先在部署侧完成 CNI、DNS、节点与回流隔离实测，再开启开关，详见 [deploy/self-hosted/sandbox/README.md](../../deploy/self-hosted/sandbox/README.md)）。
   - 关闭/排空：在线将相关 Caller 的 `maxQueued` 置 `0` 阻断新受理，保留 `maxActive` 让已排队任务继续执行。待所有实例收敛至 `terminated`/`cancelled` 且 `kubectl -n ap-sandbox get pods,secrets -l app.kubernetes.io/name=ap-sandbox` 清零后再关闭开关或轮换 CA。

### 在线管理 Caller

仅 CP 管理员可用。使用管理 Bearer，或管理员 Cookie 加 `X-AP-Context: management`（写请求另需同源 `Origin`）。业务 Key 不能管理 Caller，管理凭据不能调用业务接口。没有 Caller、模板或镜像管理页面。

以 `/v1/admin/sandbox/callers` 为根路径。下表是请求体示例，不是可连续照抄的版本号；每次写入后使用响应中的最新 `revision`。创建和增发返回 `201`，包含 `caller`、`keyId`、`token`，禁止输出到终端、日志或流水线；由受控客户端将明文直接交给调用方凭据库（集群内使用 Secret）。其余成功响应为 `200`，不含明文或摘要。

| 请求 | 输入与结果 |
|---|---|
| `POST /v1/admin/sandbox/callers` | `{"callerId":"batch","maxActive":2,"maxQueued":8}`，默认启用，无公网和模型权限，签发首枚 Key。 |
| `GET /v1/admin/sandbox/callers`、`GET /v1/admin/sandbox/callers/batch` | 列表 `items` 或详情含策略、`enabled`、`revision`、`keyIds`。 |
| `PATCH /v1/admin/sandbox/callers/batch` | `{"revision":1,"maxActive":4,"allowInternet":false,"gateway":{"models":["example-model"],"maxRequests":100,"maxConcurrent":2}}`。省略项不变，`gateway:null` 撤销模型权限，`enabled:false` 禁用。 |
| `POST /v1/admin/sandbox/callers/batch/tokens` | `{"revision":2}`。先增发，切换调用方，分别用新旧 Key 查询原创建键确认归属，再撤旧。 |
| `DELETE /v1/admin/sandbox/callers/batch/tokens/{keyId}?revision=3` | 仅撤指定 Key，允许撤最后一枚。确认旧 Key 返回 401，新 Key 仍能查回同一现场。 |

成功即 SQLite 已提交，无需重启。非法输入返回 400；ID 已占用或写入冲突返回 409，重新读取后决定是否修改。签发回执丢失不会重放明文，比较变更前后 Key ID，确认并撤销未交付的 Key 后再签。禁用或无 Key 不释放 ID；新业务鉴权失败，排队任务不再出队，装配中失权转清理。降额不驱逐；仅阻断新建可设 `maxQueued:0`，暂停出队用 `maxActive:0`。收紧网络或模型策略不追溯撤回已交付的网络或凭据，需立即终止时在禁用前用有效 Caller 删除现场。清理不依赖 Caller 登录。授权存储不可读时不放行，也不据此判定撤权。

**升级与恢复**：首次启用前按[存储升级与恢复](storage-upgrades.md)备份一致库，核对旧 Secret 和现有归属。旧配置每项需合法 ID、显式非负配额及至少一个 ≥32 字节、不重复且不与管理凭据混用的 Token。非法输入整批拒绝；修正后再启动。漏配历史 ID 保留但不可登记或补签；若首次导入遗漏，停写核对备份后用升级前一致库和正确输入重新迁移。成功后移除旧环境变量引用并停用旧 Secret，后续重启忽略旧输入。恢复旧备份可能恢复旧摘要，回退旧 CP 还会重新读取旧 Secret：隔离业务入口，核对备份后所有撤销、禁用和策略变化，重新轮换并验证失效凭据，确认后才恢复流量。数据库不含可找回的 Key。

**上线核验**：记录 CP Pod UID 与重启次数，在同一进程中登记、调权、轮换，分别用两个 Caller 查询 `GET /v1/sandbox/capabilities`、创建并查回原键、交叉访问应为 404。对照部署上限核验受限网络和新模型注入；再次核对 UID 和重启次数未变。

### 在线管理模板与统一 Daemon

与 Caller 共用同一管理员鉴权、management 上下文、同源写保护与 `Cache-Control: no-store`，业务 Caller 不能管理。无物理删除，无 Web 管理页面，提交至 SQLite 即对后续新请求生效。

| 请求 | 输入与结果 |
|---|---|
| `GET /v1/admin/sandbox/daemon` | 返回 `{"imageDigest": null, "revision": 0}`（未登记）或当前统一 daemon digest 与 `revision`。 |
| `PUT /v1/admin/sandbox/daemon` | `{"imageDigest":"registry.example.internal/ap/ap-sandbox-daemon@sha256:<64-hex>","revision":0}`。首次登记传 `revision: 0`，后续 CAS 更新传当前 `revision`，过期返回 409。 |
| `POST /v1/admin/sandbox/templates` | 最少提供 `name`、`imageDigest`、`uid`、`gid`；缺省 `platform="linux/amd64"`、`defaultWorkdir="/work"`、`defaultNetwork="none"`、`resourceProfile="standard"`、`defaultEnv={}`、`enabled=true`、`revision=1`。重名返回 409；禁止传入敏感或保留环境变量。 |
| `GET /v1/admin/sandbox/templates`、`GET /v1/admin/sandbox/templates/{name}` | 返回全部模板（含停用项），按名称升序。 |
| `PATCH /v1/admin/sandbox/templates/{name}` | 必带当前 `revision` 与至少一项待改字段；名称不可改，未提供字段不变，`defaultEnv` 整体替换（`{}` 清空），`enabled: false` 停用。过期 `revision` 返回 409。 |

未登记统一 daemon 时，普通 `GET /v1/sandbox/templates`、`GET /v1/sandbox/templates/{name}` 与新 `POST /v1/sandboxes` 均返回 `503 SANDBOX_UNAVAILABLE`；仅当已登记统一 daemon 且无启用模板时列表返回 `200 {"items":[]}`；数据库读失败或存量资产非法返回 `503`，不伪装为空列表且不向普通 Caller 暴露排障信息。若存量模板或 daemon 记录不符合当前校验规则，管理端 `GET` 返回 `500 INTERNAL` 并在错误消息中仅提供安全的模板名与 `revision` 定位（不回显敏感 `defaultEnv` 或原始坏值，不伪造 `200 {}`），管理员可凭该 `revision` 通过 `PATCH /v1/admin/sandbox/templates/{name}`（须显式修复非法字段，可同时 `enabled: false`）或 `PUT /v1/admin/sandbox/daemon` 完成在线修复。更新或停用模板、升级统一 daemon 只影响新受理，不修改或取消排队中、准备中、运行中及历史实例的原快照；旧 `createKey` 仍按原始默认值与快照重放。

**升级与回退**：旧版使用 `CONTROL_PLANE_SANDBOX_TEMPLATES_JSON` 的站点升级前，须按[存储升级与恢复](storage-upgrades.md)停写备份一致库并保留原模板配置（无自动导入）。升级后由管理员手动登记统一 daemon 与模板，并从部署清单移除旧环境变量；历史实例快照不被改写。如需回退至旧版 CP，须恢复升级前数据库备份及原部署中的模板环境变量配置。

### 4. 反向代理与 Ingress 传输要求

Sandbox 数据面包含大文件流式上传、长轮询等待与流式导出，每一跳反向代理 / Ingress 必须满足：

| 项目 | 最低要求 | 常见陷阱 |
| --- | --- | --- |
| **上传请求体大小** | 至少允许完整 **128 MiB** 单文件/目录上传 | Nginx 默认 `1m`（需针对 Sandbox 路由单独设 `proxy-body-size: 132m` 等，勿盲目放宽全局所有应用） |
| **上传/响应缓冲** | 关闭上传整包预缓冲与导出/日志响应整包缓冲，禁用改写响应字节的压缩或转换 | 开启响应缓冲会导致导出延迟至整包结束才吐出，或破坏流式进度与内存预算；修改字节会令 `X-AP-Slice-SHA256` / `archiveSha256` 校验失败 |
| **单请求读/写与上游等待超时** | 响应头等待 > **30s**（覆盖 `waitMs=30000` 及网络余量）；单请求读写总时长覆盖合法的 **120s**（单文件上传）与 **300s**（目录上传/导出）及返回开销 | **Traefik v3 默认 `respondingTimeouts.readTimeout` 为 `60s`**，持续推进但总时长超过 60s 的合法慢上传会在 60s 被提前断连，需在对应入口显式调大 `readTimeout`（例如 `>= 360s`） |
| **导出响应体积** | 允许 **256 MiB** 压缩包之外的清单 JSON 与 `multipart/mixed` 分隔符开销 | 代理侧响应体硬截断会导致缺失结束边界 `--<boundary>--` |
| **自动重试** | **禁止**对 `POST` / `DELETE` 等变更请求开启代理层自动重放 | 变更恢复由调用方凭操作键走只读 GET 完成 |

**慢上传排查与入口归属（关联 #599）**：AP 侧 `cmd/control-plane` 未设置全局 `ReadTimeout`/`WriteTimeout`，`POST /v1/sandboxes/{id}/uploads` → K8s mTLS `StreamUpload` → daemon `handlePostUpload` 均放开了写截止并按 30s 逐块刷新读/写空闲超时，总预算为 120s（单文件）/ 300s（目录），不存在 60s 截断。当入口代理（归属部署方外部 GitOps / Ingress 控制器配置，不在 AP 仓内）在约 60s 提前中断上游请求流时，daemon 收到未达 EOF 的中断流会按 fail-closed 记录 `failed / SANDBOX_DIGEST_MISMATCH` 且不发布残缺文件。排查与修复步骤：
1. 在部署方外部入口清单中仅针对 CP/Sandbox 入口调大读取超时（不关闭全局超时，也不无差别放宽无关应用）：例如 Traefik 在对应 HTTPS entrypoint 设置 `transport.respondingTimeouts.readTimeout >= 360s`，NGINX 设置 `client_body_timeout >= 360s` 与 `proxy_read_timeout >= 360s`；
2. 同一现场分别直连 CP 与经真实 HTTPS 入口发送固定 64 KiB 文件（1 KiB/块、间隔约 1.08s，总计约 68s），核对两侧均返回 `201 committed`、按原键 `GET /upload-keys/{uploadKey}` 为 `committed` 且下载字节与 SHA-256 一致；同时再验真实断流或错误摘要仍拒不落盘。

单文件下载需要支持 `GET /v1/files` 的 v1 daemon。更新 CP 和模板固定的 daemon digest；原 Pod 不会自动升级。旧 daemon 缺路由时公开接口返回 `503 SANDBOX_UNAVAILABLE`，不是文件缺失；原现场仍可显式使用 `POST /exports`。代理须保留长度和摘要头，不压缩、不缓冲，首包等待要覆盖计算摘要的时间（导出总预算 300 秒，受现场绝对截止限制）。

### 5. 运行仓内黑盒验收程序（`cmd/sandbox-smoke`）

`cmd/sandbox-smoke` 是仓库内部自验入口（纯 Go 标准库，零 CP/K8s/SQLite 内部依赖），显式指定目标实例与凭据，不自动探测集群：

```bash
export AP_SANDBOX_TOKEN="<caller-bearer-from-secret-vault>"
go run ./cmd/sandbox-smoke \
  -base-url "https://ap.example.internal" \
  -template "node24-offline" \
  -ca-file "/path/to/private-ca.crt" \
  -timeout 5m
```

- 成功路径完成：能力/模板发现 → 创建与等待就绪 → 目录 `tar.gz` 上传与单文件替换 → 两轮 Exec（验证工作区与 `$HOME` 跨轮持久化及同一 Pod UID）→ 分流分片日志摘要与 EOF 校验 → `multipart/mixed` 导出与清单逐项校验并原子落盘 → `DELETE` 与终态确认 → 保留期内元数据 `200` 与在线内容 `410` 校验。
- 失败路径保留关联诊断目录（`correlation.json`，不含凭据与敏感输入），**交付校验或落盘失败绝不自动发送 `DELETE`**。
- 写请求断连、收到 502/504 或 `SANDBOX_OPERATION_UNKNOWN` 时，程序只按原键查回，不重发写请求。若输出 `ambiguous_responses`，即使最终交付成功，也应单独核查原请求和入口异常。`deleted=true` 表示已确认原现场按调用方意图终止，不等同于运维侧已完成资源清点。
- 运行结束后，由运维侧独立核对 `kubectl -n ap-sandbox get pods,secrets,resourcequota` 无本次试验残留。

### 6. 异常排查、排空与未决人工处置

执行授权只存在 Gateway 进程内。管理面与 `:8082` 必须指向同一有效实例；自托管使用单副本 `Recreate`。**升级会同时中断常驻 Worker 的 `:8080` 和临时执行的 `:8082`**，新请求可能失败，在途推理流也可能断开。按[共享网关升级说明](gateway-and-executions.md)安排维护窗口，提前暂停新模型任务并等在途任务结束，不要并行扩容。重启会丢失原授权，后续模型请求可能返回 401。已 Ready 的现场仍可读日志、导出和删除；CP 不补签、不重放。

Create 的 202 只代表入队。轮询原 ID 的 `terminationReason`：`gateway_capacity_exhausted` 表示网关明确拒绝登记（含墓碑的登记池已满），等待旧授权到期；`gateway_unavailable` 表示实例探测失败，检查管理面连通性与配置；`gateway_registration_unknown` 表示 PUT 结果不明，不要自动重发。其他准备失败仍可能是 `provisioning_failed`。

原 Pod 和 Secret 均确认清理后释放全局和 Caller 算力槽。仅剩撤权的记录仍为 `terminating`，不开始保留期；重启后继续撤权。未知登记可能晚于 DELETE 生效，单次 DELETE 成功不足以结案，须等确认失效或授权到期。

仅剩撤权的记录数达到全局或当前 Caller 的 `maxActive` 时，暂停对应范围内 `gateway-only`、`internet-gateway` 的新出队；已启动的现场仍可能进入撤权阶段。`none`、`internet` 可以越过这些等待项，仍受原有队列和算力配额约束。撤权恢复后自动继续出队，排队超时规则不变。

- **Sandbox 处于 `writeFenced: true`**：表示存在未确认结果的上传或 Exec，CP 后台协调器会自动按原 Pod UID 向 daemon 核对并在窗口内解封或按 `write_fence_timeout` 回收。调用方或运维无需也不应通过高频 `GET` 推进协调；如不再需要该现场，可直接调用 `DELETE` 立即回收。
- **Pod 异常退出或丢失**：查看 `GET /v1/sandboxes/{sandboxId}` 的 `terminationReason`（`oom_killed`、`deadline_exceeded`、`pod_lost`、`daemon_unhealthy` 等）及 `kubectl -n ap-sandbox describe pod sbx-<id>`。CP 绝不会自动创建替身 Pod 重跑历史命令。
- **未决清理记录（`unresolved_since`）**：若发生创建回执 `unknown` 后持续 404、同名非归属对象冲突或删 Pod 卡死，CP 会安全保底不盲删、不提前释放活跃配额。按 [deploy/self-hosted/sandbox/README.md#53-未决清理记录unresolved_since安全人工核对与结案路径](../../deploy/self-hosted/sandbox/README.md#53-未决清理记录unresolved_since安全人工核对与结案路径) 停 CP、备份 SQLite、核对集群审计日志后按精确 `creation_id` 结案，严禁直接手改 `state='terminated'`。

---

## 二、外部 HTTP 程序接入指南

### 1. 认证与发现

所有请求携带专用 Caller 凭据：`Authorization: Bearer $AP_SANDBOX_TOKEN`（仅提供管理 Token 或网页 Cookie 返回 `401 UNAUTHORIZED`）。跨 Caller 访问任何资源或操作键均返回与“不存在”完全同形的 `404 SANDBOX_NOT_FOUND`。

```bash
# 1. 查询能力、配额与限额
curl -fsS -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  "https://ap.example.internal/v1/sandbox/capabilities"

# 2. 查询可用固定 digest 模板
curl -fsS -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  "https://ap.example.internal/v1/sandbox/templates"
```

模板列表展示的是配置，不是授权。创建前以当前 Caller 的 `allowedNetworks` 判断可选模式；若模板的 `defaultNetwork` 不在其中，请显式选择符合任务要求的可用模式。`modelCapabilityEnabled` 不能单独判断是否允许联网。

查看 `modelCapabilityEnabled`、`gateway` 与 `allowedNetworks`（仅列出当前部署与该 Caller 实际可用的模式组合，取自 `none` / `gateway-only` / `internet` / `internet-gateway`）；默认未启用公网与模型能力时为 `modelCapabilityEnabled: false`、`gateway: null`、`allowedNetworks: ["none"]`，请求未开放或未授权的模式不会静默降级。当 `modelCapabilityEnabled` 为 `true` 时，`gateway` 仅返回当前 Caller 在每个新现场可登记的 `models`、`protocols`、`maxRequests`、`maxConcurrent`（不代表实时余量、网关健康或任意模型与协议组合保证，不含网关地址、凭据或摘要）；平台关闭或 Caller 无网关策略时 `gateway` 显式为 `null`。

`ready` 表示 CP 已确认运行环境就绪，不证明公网或 DNS 可达。联网超时先核对 Pod 的 `ap.sandbox/network` 标签和部署侧实际生效的 DNS、出站策略；同时用 `none` 做反向验证，排除其他策略意外放行。

`internet-gateway` 现场即使已就绪，新请求注入模型凭据仍需同时具备公网和网关权限。关闭公网返回 `422 SANDBOX_INTERNET_CAPABILITY_DISABLED`，撤销 Caller 公网权限返回 `403 SANDBOX_CAPABILITY_FORBIDDEN`。旧键可查回；这不会切断已有连接或使已交付的令牌立即失效，紧急回收须删除现场。

`gateway-only` 和 `internet-gateway` 现场可用同一令牌访问 `:8082` 的三个 POST 入口：`/v1/responses`（`responses`）、`/v1/chat/completions`（`chat`）、`/v1/messages`（`messages`）。按客户端协议选择对应路径，无需在 Caller 中添加协议字段。三个入口共用现场的精确模型白名单、累计请求数、并发上限和有效期。未配置对应上游时返回 `503 protocol_not_configured`，不会改走其他协议。

**升级前**核对三个上游槽中同名模型的实际去向，排空使用模型网关的现场和队列。协议集合参与策略指纹：旧授权不会自动扩权或重签；旧指纹的排队请求不能出队，准备中的请求可能终止，已就绪现场的新凭据注入会被拒绝。需要三协议时创建新现场。按原键查回、普通命令和文件导出不因此扩权或重放。

**长任务先读两次上限。** `GET /v1/sandbox/capabilities` 的 `limits.ttlSeconds.max`、`limits.execTimeoutSeconds.max` 是部署上限。`CONTROL_PLANE_SANDBOX_MAX_TTL_SECONDS` 默认 7200、可配范围 1800..28800，`CONTROL_PLANE_SANDBOX_MAX_EXEC_TIMEOUT_SECONDS` 默认 3600、可配范围 300..25200，后者不得超过前者。请求默认仍是 TTL 1800、Exec 300、idle 300 秒（idle 范围 30..1800）。申请 `ttlSeconds: 28800` 后，现场 `execMaxTimeoutSeconds` 在 `readyAt` 为 `null` 时也为 `null`，包括未就绪便终止的现场。曾就绪后取当前部署与原 Pod 声明的较小值；旧 daemon 或升级前已就绪现场按 3600。只有 `ready` 状态可以提交新轮次。旧 CP 不返回新字段时不要提交长轮次。

新键超限为 `400 INVALID_ARGUMENT`，不占键、不派发。收紧上限不改原键重放、冲突、已受理预算或截止。`deadlineAt` 从出队起算，包含装配时间；`timeoutSeconds: 25200` 只是单轮请求预算。即使剩余时间更短也能受理，实际截止取派发前当前时间加预算与 `deadlineAt` 的较早者。要连续跑 6h，先扣除初始化和交付余量。执行中不计闲置；活动释放后重新计 idle，GET、长轮询、读日志都不续租。看到 `waitTimedOut` 仅表示本次等待结束。区分 `terminatedBy` 的 `exec_timeout`、`caller_kill`、`sandbox_deadline` 与现场 `terminationReason` 的 `idle_timeout`、`deadline_exceeded`；现场先消失时可能只能得到 `lost`，不可推断已成功。

### 2. 三类操作键纪律与断线恢复

**核心规则**：发送任何创建、上传或执行写请求**之前**，客户端必须先生成并本地持久化对应的 `Idempotency-Key`（格式 `^[A-Za-z0-9._:-]{1,128}$，禁 `.` / `..`）。

| 写操作 | 作用域 | 丢响应后的只读找回接口 | 纪律 |
| --- | --- | --- | --- |
| 创建 Sandbox | `(callerId, createKey)` | `GET /v1/sandbox/create-keys/{createKey}` | 先找回 `sandboxId`，不盲目换键新建 |
| 上传目录/单文件 | `(callerId, sandboxId, uploadKey)` | `GET /v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}` | 查回原提交回执，不重传文件、不覆盖后续修改 |
| 提交 Exec | `(callerId, sandboxId, opKey)` | `GET /v1/sandboxes/{sandboxId}/exec-keys/{opKey}` | 查回原 `execId` 与状态，不重输 `stdin`、不凭“最新一条”猜测 |

- 同键同规范指纹重放返回 `200` 原记录，不产生第二次副作用（其中上传端点仅在原上传已 `committed` 时返 `200`；若处于 `starting` 返 `409 SANDBOX_UPLOAD_IN_PROGRESS`、`unknown` 返 `409 SANDBOX_WRITE_FENCED`、`failed` 返 `409 SANDBOX_UPLOAD_KEY_FAILED`）；同键改参数返回 `409 SANDBOX_IDEMPOTENCY_CONFLICT`。
- `404` 或超过 24 小时保留期清理不证明从未执行，**禁止把未查到或未知状态当成自动换键重跑的许可**。

#### 断线后找回现场、执行记录和单个文件

创建时传入 `labels`。以下示例先找出同时满足两项标签的现场，核对 `createKey` 后设置 `SANDBOX_ID`。两种列表均用 `nextCursor` 作为下一页 `cursor`，直到返回 `null`；保持过滤条件不变，分页不是快照。历史只反映已保存状态，按 `opKey` 确认轮次，需要等待时用原 `execId` 长轮询。

```bash
curl -fsSG "$BASE/v1/sandboxes" -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  --data-urlencode 'label=project:example' --data-urlencode 'label=batch:run-001'
curl -fsS "$BASE/v1/sandboxes/$SANDBOX_ID/execs?limit=20" -H "Authorization: Bearer $AP_SANDBOX_TOKEN"
```

单文件仅限 `workspace/`、`inputs/`、`outputs/` 下不经符号链接的普通文件（≤128 MiB）。下载与上传、执行、归档互斥，忙时遵从 `Retry-After`，不刷新空闲计时。用同目录临时文件接收，核对 200、长度和摘要再原子替换；失败保留现场，在截止前重读，不重跑 Exec。

`X-AP-Source: sandbox` 表示文件由现场提供，摘要验证传输完整性，不证明内容可信。目录、符号链接和特殊文件返回 `422 SANDBOX_ARCHIVE_INVALID`。收到 `504 SANDBOX_OPERATION_UNKNOWN` 时丢弃临时文件并重新下载；该 GET 没有操作键。

```bash
(
  set -eu
  tmp=$(mktemp ./answer.md.XXXXXX)
  trap 'rm -f "$tmp" "$tmp.headers"' EXIT
  status=$(curl -fsSG "$BASE/v1/sandboxes/$SANDBOX_ID/files" \
    -H "Authorization: Bearer $AP_SANDBOX_TOKEN" --data-urlencode 'path=outputs/answer.md' \
    -D "$tmp.headers" -o "$tmp" -w '%{http_code}')
  test "$status" = 200
  length=$(awk 'tolower($1)=="content-length:" {sub(/\r$/, "", $2); print $2}' "$tmp.headers")
  digest=$(awk 'tolower($1)=="x-ap-content-sha256:" {sub(/\r$/, "", $2); print $2}' "$tmp.headers")
  test "$(wc -c < "$tmp")" -eq "$length"
  if command -v sha256sum >/dev/null; then
    actual=$(sha256sum "$tmp")
  else
    actual=$(shasum -a 256 "$tmp")
  fi
  test "${actual%% *}" = "$digest"
  mv -f "$tmp" ./answer.md
)
```

### 3. 典型生命周期调用（脱敏示例）

```bash
BASE="https://ap.example.internal"

# 1) 创建并等待 ready（轮询 GET /v1/sandboxes/{id}，不使用 waitMs）
CREATE_KEY="job-001-create"
curl -fsS -X POST "$BASE/v1/sandboxes" \
  -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $CREATE_KEY" \
  -d '{"template":"node24-offline","network":"none","ttlSeconds":600,"idleTimeoutSeconds":300}'

# 2) 上传初始目录（tar.gz）或替换单文件（application/octet-stream）
UPLOAD_SHA="$(sha256sum project.tar.gz | awk '{print $1}')"
curl -fsS -X POST "$BASE/v1/sandboxes/${SANDBOX_ID}/uploads" \
  -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  -H "Idempotency-Key: job-001-upload-dir" \
  -H "X-AP-Upload-Mode: directory" \
  -H "X-AP-Upload-Target: /work/workspace" \
  -H "X-AP-Content-SHA256: $UPLOAD_SHA" \
  -H "Content-Type: application/gzip" \
  --data-binary @project.tar.gz

# 3) 提交 Exec（同步等待 daemon 受理，返回 202 + execId；若模板 defaultWorkdir 为默认 /work，上传项目后请显式传 cwd: "/work/workspace" 或选用项目型模板）
curl -fsS -X POST "$BASE/v1/sandboxes/${SANDBOX_ID}/execs" \
  -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: job-001-exec-1" \
  -d '{"argv":["/bin/sh","-c","ls -la /work/workspace"],"cwd":"/work/workspace","timeoutSeconds":120}'

# 4) 有界等待完成（waitMs 0..30000；断开连接不会杀远端命令）
curl -fsS -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  "$BASE/v1/sandboxes/${SANDBOX_ID}/execs/${EXEC_ID}?waitMs=30000"

# 5) 主动终止在途命令（不销毁沙箱）
curl -fsS -X POST "$BASE/v1/sandboxes/${SANDBOX_ID}/execs/${EXEC_ID}/kill" \
  -H "Authorization: Bearer $AP_SANDBOX_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"gracePeriodSeconds":2}'
```

- 同一时刻只允许一个修改或要求稳定现场的活动（上传 / Exec / 导出）；并发竞争返回 `409 SANDBOX_BUSY` 并附 `Retry-After`，未占位时可原键退避重试。
- 跨轮次保留 `/work` 与 `$HOME` 文件，**不承诺后台守护进程跨轮存活**（每轮结束按 PID 1 与进程组清场）。
- 区分 `waitTimedOut: true`（本次 HTTP 查询等待达到 `waitMs`，命令仍在运行）与 `timedOut: true`（远端命令达到 `timeoutSeconds` 被终止）。

### 4. 日志拉取、稳定导出校验与资源释放

1. **分片读取日志**：分别调用 `GET /v1/sandboxes/{sandboxId}/execs/{execId}/logs?stream=stdout|stderr&offset=<n>&maxBytes=<m>`（默认 `1 MiB`，上限 `4 MiB`）。
   - 逐片校验 `X-AP-Slice-SHA256` 与实际响应体 SHA-256 一致；
   - 按 `X-AP-Next-Offset` 续读，**仅在 `X-AP-EOF: true` 且 `nextOffset == totalBytes` 时判定读完**；
   - 检查 `X-AP-Truncated`、`X-AP-Emitted-Bytes` 与 `X-AP-Total-Bytes`（单流最多留存 16 MiB，全沙箱 192 MiB）；`offset > totalBytes` 返回 `416 SANDBOX_LOG_OFFSET_OUT_OF_RANGE`。
2. **稳定导出与强制完整性核验**：调用 `POST /v1/sandboxes/{sandboxId}/exports`（请求体指定相对 `/work` 的 `paths` 与可选 `exclude`），响应为 `multipart/mixed`（`X-AP-Export-Format: multipart-tar-gzip-v1`、`X-AP-Source: sandbox`）：
   - 流式将 Part 1（`archive`，`application/gzip`）写入临时文件并计算 SHA-256 与字节数；
   - 读取 Part 2（`manifest`，`application/json`）并**确认流以 `--<boundary>--` 正常结束**；
   - 校验 `manifest.complete === true`、`source === "sandbox"`、`sandboxId`、`podUid`、`archiveBytes`、`archiveSha256`、`uncompressedBytes` 与 `entryCount === entries.length`；
   - 将下载物视为不可信输入：禁止自动执行，校验每个 tar 条目无前导 `/`、无 `..`、无重名、无越界符号链接，且路径/类型/大小/权限/文件 SHA-256/链接目标与 `entries[]` 一一对应。
3. **交付落盘后再 `DELETE`**：
   - **任何日志断片、导出截断、缺结束边界、摘要不符或本地写盘失败，严禁发起成功路径 `DELETE`**；应删除本地临时文件，在 `deadlineAt` 到期前按保存的 `sandboxId` / `execId` 重取，不重跑命令。
   - 仅在全部必需结果校验通过并原子落盘后，调用 `DELETE /v1/sandboxes/{sandboxId}`。
   - `DELETE` 返回 `202` 仅表示停止意图已持久化，需继续轮询 `GET /v1/sandboxes/{sandboxId}` 直至 `state: "terminated"`。
   - 终态后元数据与三类键保留 **24 小时**（可查 `200`，`contentAvailable: false`），在线日志与导出返回 `410 SANDBOX_CONTENT_UNAVAILABLE`；超过保留期清理后返回 `404`。

### 4.1 原生 Codex：一次装配，多轮调用，逐轮交付

以下是受控 `internet-gateway` 样本，不是默认开放建议。按[部署指南 §7.4–7.6](../../deploy/self-hosted/sandbox/README.md)核验网络和依赖，上传项目至 `/work/workspace`，无密钥原生配置与 Skill 至 `/work/inputs/codex-home`。一次普通 Exec（`injectGateway: false`）运行 `npm install -g --prefix /work/tools @openai/codex@0.179.0`，独立 Exec 核对版本。`gateway-only` 须事先离线提供工具。每次模型 Exec 都指定 `cwd: "/work/workspace"`、`env: {"CODEX_HOME":"/work/inputs/codex-home"}`、`injectGateway: true`，通过 `stdinBase64` 传新 Prompt：

```text
首轮 argv = ["/work/tools/bin/codex","exec","--json","--skip-git-repo-check","-o","/work/outputs/answer-<轮次唯一ID>.txt","-"]
续聊 argv = ["/work/tools/bin/codex","exec","resume","--json","--skip-git-repo-check","-o","/work/outputs/answer-<新唯一ID>.txt","<原生会话ID>","-"]
```

- 每轮生成未用过的随机文件名，确认不存在（包括符号链接），场外保存 `sandboxId`、原生事件中的会话 ID、路径和 `opKey`。断线先查原键，再 GET 原 Exec；只有明确发新 Prompt 才换键和路径。不要用 `--last` 猜会话。Kill 后可能仍能按 ID Resume，但不保证中断操作恢复或跨 Pod 续聊。普通 Exec 的 PATH 不代表登录 Shell：让 Agent 实际用 `/work/bin/uv` 等绝对路径跑项目检查，核对工具事件与结果；用户也可自行配置 `.profile`，daemon 不改写。
- 0.179.0 的两种命令均提供 `-o/--output-last-message`。daemon 预建 `/work/outputs`，**不代表原生隔离允许写入**。先在目标版本用正常短回答对照未截断的最后回答，核验可写和内容一致；若只许工作区，改用 `/work/workspace/results/<唯一名>`，预建父目录，不关闭隔离。日志只保留前缀，`stdoutBytes` 是排空量，`stdoutRetainedBytes` 是可读量，stderr 同理。截断不等于已丢回答，也不能仅凭退出码 0 报交付。
- 原键查回 → 确认 Exec `succeeded`、退出码 0、无失败事件 → `POST .../exports`，例如 `{"paths":["outputs/answer-<轮次唯一ID>.txt"],"format":"tar+gzip"}`（替代路径用 `workspace/results/...`）→ 按 §4 验清单、文件摘要、回答完整性与原子落盘 → 再 DELETE。仅导出指定成果，不带 HOME、会话或凭据。分别对照 `turn.failed`、超时、Kill 和预置旧文件，记录前后摘要、缺失、空文件、旧内容或部分写入；这些是待测结果，不预设 CLI 行为。截断后不能判定完整、文件异常或落盘失败时保留唯一现场，报告剩余 TTL 和 idle 风险，不自动重跑或删除。
- **分开报告进程成功、回答已交付、代码通过测试。** 新建 `none` 现场，只上传必要源码、可信原始测试和隐藏测试，限时独立复验；宿主机不执行模型产物。验证配置生成时初始样本不得含目标配置。验证记忆时首轮随机校验词仅在驱动侧留单向摘要，场外比对，后续命令、Prompt、工作文件不回填答案；记录非零退出但后续恢复的工具事件。

### 5. 常见错误分类与处理策略

| HTTP / 错误码 | 含义 | 客户端建议动作 |
| --- | --- | --- |
| `401 UNAUTHORIZED` | 凭据缺失、无效或已轮换失效 | 检查 Caller Bearer，不重试旧密钥 |
| `404 SANDBOX_NOT_FOUND` | 沙箱/键/Exec 不存在、跨 Caller 或已过 24h 清理 | 停止操作，绝不据此自动换键重跑 |
| `409 SANDBOX_BUSY` | 已有在途上传/导出/Exec（附 `Retry-After`） | 按 `Retry-After` 退避，未占键可原键重试 |
| `409 SANDBOX_WRITE_FENCED` | 存在结果未确认的遗留写操作 | 只读 GET 观察原操作键收敛，或直接 `DELETE` 放弃现场 |
| `409 SANDBOX_IDEMPOTENCY_CONFLICT` | 同键参数/摘要不一致 | 修正请求或核对客户端键管理 bug，勿强行覆盖 |
| `409 SANDBOX_UPLOAD_TARGET_EXISTS` | 目录目标已存在 | 改用单文件 `file` 模式或新目标路径 |
| `410 SANDBOX_CONTENT_UNAVAILABLE` | 现场已终止或 Pod 已丢失，在线文件/日志不可用 | 仅读取保留期内的历史元数据，不再尝试下载内容 |
| `413 SANDBOX_PAYLOAD_TOO_LARGE` | 超过 128 MiB 上传或 256 MiB 导出上限 | 缩减载荷或增加 `exclude` 规则 |
| `422 SANDBOX_INTERNET_CAPABILITY_DISABLED` / `SANDBOX_MODEL_CAPABILITY_DISABLED` / `SANDBOX_INJECT_GATEWAY_DISALLOWED` | 部署未启用公网或模型能力，或在无网关模式（`none` / `internet`）请求 `injectGateway: true` | 按 `/v1/sandbox/capabilities` 返回的 `allowedNetworks` 选择已开放模式，普通命令保持 `injectGateway: false` |
| `429 SANDBOX_QUEUE_FULL` | 全局或 Caller 排队已满（附 `Retry-After`） | 按 `Retry-After` 退避，复用原 `createKey` |
| `503` / `504 SANDBOX_OPERATION_UNKNOWN` | CP 与 daemon 间派发结果未知（已写封锁） | **不要换键重发**；用原 `uploadKey` / `opKey` 只读 GET 观察后台收敛 |
