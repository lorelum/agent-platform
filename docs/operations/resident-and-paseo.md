# 常驻环境与 Paseo 运维

本文涵盖常驻镜像发布候选登记、固定组合显式更新、Central Paseo 准入与 Worker Bridge 证书、AP Custom 运维、数据保留边界及 DB 丢失恢复。返回[运维总入口](ops-runbook.md)。

---

## 常驻完整候选与固定组合

常驻环境以 `resident-worker` 为公共基座，入口为 `/usr/local/bin/resident-start`。新建或恢复缺失的 Deployment 默认通过 Kubernetes 只读 `image` 卷，将 `codex-assets`、`omp-assets` 中的 `opt/agent-assets/<agent>` 分别挂到 `/opt/agents/<agent>`。启用 AP Custom 且固定组合声明 `ompCustomImageVolumeVersion: "1"` 时，OMP 同一镜像卷追加 `opt/agent-assets/omp-custom/runner` 到 `/opt/agents/omp-custom/runner` 的独立挂载；未声明时 Custom 仍使用复制。程序卷随 Pod 重建，不属于 PVC 备份或删除范围。

实例的 `resident.combination` 固定基座与所选资产引用。创建受理事务一次性固定完整候选；重启、故障恢复与 `release/wake` 不解析共享最新引用。候选登记、CP 升级均不会自动滚动旧实例。

先按[自托管预检](../getting-started/self-hosting.md)确认可执行镜像卷与 `subPath`。核对 Deployment 和实际 Pod：`codex-program` 的 `image.reference` 应等于固定引用，主容器只读挂载 `opt/agent-assets/codex` 子目录，不再有 `codex-assets` init。已有合法复制布局在对应 Agent 引用不变时保留，释放再唤醒或只更新其他组件也仍复制；显式更换 Codex 引用才切换既有模板。纯 Codex 两种布局都可按下文纳管，来源冲突或残缺时拒绝登记。

回退至不识别镜像卷的旧 CP 时，不能只回退二进制：

1. 在维护窗口通知用户运行中改模板会换 Pod，排空工作并停止自动对拍。盘点已切换的 Deployment（包括零副本），记录各自固定引用、副本期望与原模板。
2. 对不支持 Codex 镜像卷的版本，将 `codex-program` 改回 `emptyDir`，主容器只读挂载整卷到 `/opt/agents/codex`，去掉 `subPath`。恢复同一固定镜像的 `codex-assets` init，可写挂载该整卷至同一路径，执行 `/usr/local/bin/export-agent-assets /opt/agents/codex`，资源与主容器一致。
3. 保留目标 CP 支持的 OMP 布局；若目标只支持 OMP 复制，同样恢复固定 `omp-assets` init 和 `emptyDir`，按原 Custom 选择恢复 `--custom-enabled`。双复制时 `codex-assets` 必须在下标 0、`omp-assets` 之前。
4. 核对原副本期望、PVC、Secret、身份和固定引用未变，再启动旧 CP。检查首次对拍识别原目标、未再次改变 Pod 模板，运行中实例的 Pod UID 不再变化，已释放实例仍为零副本。

### 常驻镜像 CI 与发布证明

- **PR**：分开判定镜像重建与组合冒烟；未变镜像仅可复用 PR base SHA 对应成功 `main` push CI 的 digest，查不到成功记录或 digest 时从当前 checkout 构建，已解析 digest 拉取失败即报错。身份验证与深度插件回归分别按风险路径触发（规则见 [ci.yml](../../.github/workflows/ci.yml)）。
- **main**：验证通过后并行发布常驻各部件，全部完成后单独核验实际发布的组合（含离线原生协议与连接器；插件风险改动另跑深度插件回归）。仅当本次 push 前的 main 提交有成功证明，且冒烟输入、组合 digest、平台和所需范围满足时才复用。无证明时强制完整运行。其他发布任务失败时，已经上传的证明也不能作为成功来源。
- **baseline tag**：只接受同一提交的成功 `main` 证明，并核对实际发布组合 digest、运行平台与冒烟输入；缺失或过期时触发含深度插件回归的完整检查，证明损坏或不匹配时停止发布。

`--reuse-only` 复用成功直接写本次证明或候选；可重新验证的未命中返回 42，不拉镜像、不写结果。CI 仅在缺证或可恢复的未命中时准备托管机并执行冒烟；其他错误直接阻止交付。重跑时只认对应成功 attempt 的归档。

**Paseo Central 单独处理**：输入未变且前序 SHA 镜像缺失时，只在最近的第一父链成功 main 提交中查找构建目录树完全相同的来源，按 digest 重标；不能确认则从当前 checkout 构建并验证。不改变常驻镜像和发布证明的来源。

GitHub 托管机复用 Actions 构建缓存 `paseo-central`，不依赖 GHCR 缓存包。PR 只读，main 重建时以 `mode=max` 导出 `source-pack` 等中间阶段。没有缓存时从固定源码构建；命中缓存也必须通过准入冒烟才能推送镜像。

本地复跑核心冒烟：`python3 workers/resident/test/image-smoke.py BASE CODEX OMP`（可附加 `--plugin-matrix` 或 `--identity`）。

### 发布完成后原子登记完整候选

管理员从成功的 tag 发布 CI 下载 `resident-candidate.json` 原样登记，不手拼不同批次 tag 或能力字段。登记时服务端核验完整组合结构与同批 tag，不访问 GitHub API：

```bash
curl -fsS -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  --data-binary @"$MAINT_DIR/resident-candidate.json" "$BASE/v1/resident-candidate"
curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/v1/resident-candidate"
```

也可在控制台「运行资产 → 登记候选」粘贴同一 JSON。登记不滚动旧实例。

**升级后仍看到“临时执行镜像”或 `resource not found`**：已打开的旧标签页仍可能请求 `GET /v1/framework-images` 并收到 404。使用浏览器刷新整个页面（不是卡片内刷新），无需清除站点数据。CP 对入口 HTML 不依赖构建时间判断版本，带哈希的脚本仍可长期缓存。

若仍显示旧卡片，强制刷新并用全新浏览器会话对照。记录入口 `/#/runtime-assets`、实际加载的 `RuntimeAssets-*.js` 文件名、失败请求路径和状态码，核对入口代理、静态资源与 CP 是否为同一版本，不复制凭据。当前运行资产页只管理常驻组合；`GET /v1/resident-candidate` 仅 `422 MODEL_UNAVAILABLE` 表示尚未登记，权限或服务错误请按实际响应排查。

### 新建与显式整组更新

更新前停止使用目标实例的工作会话并安排维护窗口。`GET /v1/containers/$ID` 中的 `version` 为 CAS revision；`202` 只表示新目标已持久化，后台 reconciler 才替换 Pod，不保证活动会话续接：

```bash
curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers/$ID/runtime-update-check" > "$MAINT_DIR/$ID-check.json"
# 核对 status、maintenanceRequired、target 和 preflight，确认任务和换 Pod 影响。
# OP_KEY 每次独立操作生成一次；响应未知时复用原键与原请求体，不重新拉取 revision/target。
jq '{revision,target}' "$MAINT_DIR/$ID-check.json" > "$MAINT_DIR/$ID-update.json"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -H "Idempotency-Key: $OP_KEY" --data-binary @"$MAINT_DIR/$ID-update.json" \
  "$BASE/v1/containers/$ID/runtime-update"
```

- 先保存容器可写层里的个人文件。休眠或替换 Pod 会中断终端和进程，未写入持久卷的软件与配置会丢失。`podReplacement: null` 表示无法判断，`nativeWork: unobserved` 不代表原生会话空闲。
- 默认 `mode: reject_if_busy`。有未完成 Custom Run 时返回 409，先等待任务完成并重新检查。只有接受中断风险时，才以新操作键和 `"mode":"force"` 提交；系统记录实际操作者和受理时的任务数。强制更新不取消任务，也不阻止受理后进入的新工作。
- `running` 按固定新目标替换；`released` 必须确认已完全停止才可更新，保存目标不会唤醒。两者同镜像返回 409；`failed` 可显式重试同一组合，受理后转为 `creating`。Agent 集合在创建时固定，整组更新不增删 Codex/OMP 也不重选 OMP 配置。
- 用 `GET /v1/containers/$ID/runtime-update-status` 独立只读观察实际 Deployment、Pod、镜像、init、Ready 与同 `PodUID` 健康 IPC。观测失败显示“未确认”，不把保存目标或旧 Pod 当成已完成。
- 受理结果未知时沿用原 `Idempotency-Key` 和原请求体（包括模式），重放只返回原回执。已确认失败后保留原卷和身份，修复缺项并重新检查后用新键显式恢复。源码或镜像回退不等于数据恢复，回退前先按[存储升级与恢复](storage-upgrades.md)在副本核验。

---

## Central Paseo 准入和 Worker 证书

CP 从实例 ID 派生接入域名并生成每实例独立密码 Secret（`<containerID>-paseo-password`），稳定 `server-id` 保存在 `<containerID>-paseo-identity` 中。Traefik 通配入口将客户端流量转给 `paseo-central`，Central 经私有 mTLS 调用 [CP 准入接口](../../contracts/http/paseo-admission.yaml)（`:8091`），核验密码、归属、已发布目标与当前 Pod UID 后再直连目标 Worker 的 `:4601`（终端含 `:4602`）。

### mTLS Secret 清单

| Secret | 使用方与证书材料 |
| --- | --- |
| `paseo-cp-admission` | CP 私有监听 `:8091`：`tls.crt`/`tls.key`（`serverAuth`，须覆盖下述服务名并链向同 Secret 的共享 Admission `ca.crt`），`ca.crt` 同时信任 Central 准入客户端 |
| `paseo-central-admission` | Central 准入客户端：`tls.crt`/`tls.key`（`clientAuth`，唯一 URI `spiffe://agent-platform/paseo-admission/central`），`ca.crt` 校验 CP |
| `paseo-worker-ca` | CP 持有的独立 Worker 签发根 `tls.crt` 与私钥 `tls.key` |
| `paseo-worker-probe` | CP 探测 Worker 的 mTLS 叶子 `tls.crt`/`tls.key` 与 Worker 信任客户端根 `ca.crt` |
| `paseo-central-bridge` | Central 在 `/etc/paseo-central/bridge` 使用 `worker-ca.pem`、`client.pem`、`client.key` |
| `<containerID>-bridge-tls` | CP 按 Pod UID 动态签发并由 kubelet 投射 `worker.pem`（追加 Worker CA 公钥链）、`worker.key` 与 `client-ca.pem` |

### 证书轮换与版本配对

- **CP 准入与探针叶证书热重载**：
  - `paseo-cp-admission`（挂载文件）与 `paseo-worker-probe`（集群 Secret）的叶证书续期后无需重启 CP。准入监听端禁用 TLS 会话票据（不影响既有连接），确保每次新连接均走完整握手读取最新有效叶证书；探针在旧叶有效期内非阻塞异步合并刷新，到期失效时按请求超时等待新叶并限频重试，Bridge、Terminal 与 Skills 共用同一份不可变有效快照。
  - `paseo-cp-admission` 固定启动时加载的共享 Admission `ca.crt`（支持中间 CA）。CP 优先匹配自托管短名 `control-plane`，否则匹配 `control-plane.<namespace>.svc.cluster.local`，命名空间来自 `CONTROL_PLANE_K8S_NAMESPACE`。续期必须保留启动时选定的名称；若两者都有，CP 固定短名，使用完整域名的 Central 仍需在续期时保留完整域名。
  - `paseo-worker-probe` 固定启动时的 `ca.crt` 与原有单叶、`clientAuth`、`spiffe://agent-platform/worker-bridge/central` 身份校验，不可运行期更换签发根。
  - 新材料损坏或不匹配时，旧叶仍在有效期内保旧并告警（不输出凭据），旧叶失效后拒绝新准入或探测；材料恢复有效后自动恢复，无需重启 CP。
  - **旧部署升级前提**：核对 Central 的 `PASEO_CP_URL` 主机名与服务端 SAN 匹配，服务端叶链向同一 Secret 的 `ca.crt`，探针保留原 `ca.crt` 与有效客户端叶。仅使用上述完整域名的部署不必补短名。独立服务端 CA 或两种名称均不匹配的部署需先调整；根 CA 轮换仍需协调更新信任材料并重启 CP。
- **Worker 叶证书轮换**：叶子最长有效 90 天（受签发根有效期上限约束），剩余不足 1 天时由 reconciler 撤下目标并通过 `Recreate` 更换 Pod 和私钥。签发根到期前先更新信任材料并重启 CP，再替换受影响 Worker，协调轮换 Central 的 Worker CA、Worker 客户端 CA 与客户端叶子。
- **CP 自定义 Run 链与回切**：CP 在内存用 `paseo-worker-ca` 签发最长 1 小时的 `run-control-plane` 叶子访问 Worker `:4601`，Worker 校验 `worker.pem` 链中的公开根。切换时先升级 CP 再更新 OMP Worker Pod；回切到仅接受单叶的旧 CP 前，先结束在途 Run，再用回切版本重签 Worker 叶子并核验原生连通。
- **CP 与 Central 配对升级**：作为一对在维护窗口升级或回切。新版 Central 请求 `mode: online-v2`，与旧 CP 不可混部；Central 与 Worker 同时切换到 `ap-worker-bridge.v2`（`/v1/process`）。启用 `native-argv-v1` Worker 终端时，先更新 Central 再更新 Worker（该终端以 Worker 原生用户运行，赋予终端写权限等同允许以该用户执行命令）。
- **Central 归档恢复与 WorkerOps 更新顺序**：先部署支持 `refresh_active_agent_request` 且保持旧 `refresh_agent_request` 仅刷新未归档 Agent 的 Central，再更新 resident 镜像；全部 WorkerOps 切到受保护请求后，再开启原版 Desktop 归档恢复。回退旧 WorkerOps 前先退回第一阶段 Central。
- **Release 排空语义**：Release 撤下准入目标、持久化原 Pod 排空意图，并请求 Worker 撤销待审批调用、停止活动 Run；未拿到回执时须在缩容后确认旧 Pod 已退出。密码、账号或归属变更可能需客户端重连后才对已有连接生效。

### 历史存量 immutable 身份迁移（仅旧 standalone 升级适用）

仅当存量 Worker 的 `<id>-paseo-identity` Secret 为旧版仅含 `daemon-keypair.json` 的 immutable Secret 时需要补写 `server-id`：

1. 冻结实例写入与外部 GitOps 自动复原，停止 CP 与 Central，完成同静止点 DB、Central、PVC 与 Secret 备份。
2. 停旧 Worker 前只读读取 `/root/.paseo/server-id` 并与客户端实见 `EXPECTED_SERVER_ID` 核对（必须匹配 `^srv_[A-Za-z0-9_-]{12}$`）。
3. 停旧 Worker 确认 Pod 退出后，先将原 Secret 原样备份到同命名空间临时 immutable Secret `<id>-paseo-identity-pre-central`（不可覆盖已有同名对象），再删除原对象并重建包含原 `daemon-keypair.json` + 新增 `server-id` 的 immutable Secret，回读校验无误后方可在验证完回滚备份可恢复后清理临时备份 Secret。切勿使用 `kubectl apply`、`replace --force` 或将 Secret 落盘到普通文件。

---

## AP Custom 运行环境与自动化

- **能力固定与配置分配**：新建 Worker 时在 OMP 旁勾选 Custom（创建后不可改）；在「配置与接入 → 自定义 Agent」将官方预设或个人不可变 revision 分配到指定 Worker，不重启 Pod 也不重装原生资源。移除分配只阻止新轮，不删除既有 Run 和历史。
- **专属工具与 MCP**：受管 Skill、自定义工具和可选 HTTP MCP 随仓库与 OMP 镜像版本化交付，独立于「环境装配 → Skill/MCP」。专属 HTTP MCP 凭据保存在指定 Worker 的集群 Secret（见 [Agent Run 协议](../../contracts/agent-run/v1/protocol.md)）。
- **无人值守 Run 与事件规则**：
  - 公开 API Run 与定时/事件触发均按无人值守模式运行，`ask` 策略当场拒绝；人工会话的 `ask` 由 Desktop 卡片在 60 秒截止期内审批。
  - 事件规则创建后 `source` 不可变；按返回的 `secretRef` 在 Worker 命名空间创建同名 Secret，将至少 32 字节 HMAC 密钥写入 `hmac-key`（标签：`app.kubernetes.io/managed-by=agent-platform`、`agentplatform.io/event-rule=<ruleId>`、`agentplatform.io/owner=<账号 ID>`）。Webhook 投递使用 `X-AP-Timestamp`、`X-AP-Event-ID`、`X-AP-Signature`，签名原文为 `v1\n<ruleId>\n<unixSeconds>\n<eventId>\n` 紧接原始正文。
  - 定时调度器按五字段 cron 与 IANA 时区触发；停机期间漏掉的时刻合并记为 `missed_while_offline`，暂停期间不补单；Worker 已释放或账号禁用时记为 `not_dispatched`。
- **结果文件与回退**：文本与结果文件索引保存在 CP，结果文件保存在原 OMP PVC。Worker 离线下载返回 `503`，卷替换或文件缺失返回 `410`；降级前先停用规则和计划、结束在途 Run，再恢复升级前 SQLite 备份。

---

## 常驻环境数据保留边界

> 本节为常驻环境现行数据保留边界。重启、Pod 替换与 `release/wake` 保留持久卷与集群 Secret；`purge` 会删除该实例全部角色 PVC、专属 Secret 与数据库记录，不可用于恢复。

| 类别 | 容器内路径 / 对象 | 持久载体 | 跨 Pod 替换 / release-wake 保留 | 备注与红线 |
| --- | --- | --- | --- | --- |
| 用户工作区 | `/workspace` | `workspace` PVC | 保留 | 项目代码与工作文件 |
| Codex 状态与指令 | `/root/.codex`（含会话、初始 TOML、`AGENTS.md`、原生 Plugin/信任） | `codex-home` PVC | 保留 | 已有用户配置不被默认模板覆盖；不含平台 MCP 明文密钥 |
| OMP 状态与指令 | `/var/lib/omp-state`（数据库、会话、附件、指令链接、Plugin、AP Custom 会话与结果文件） | `omp-state` PVC | 保留 | 用户原生登录写入 `agent.db` 的凭据属窄例外，卷备份按敏感数据管控 |
| 共享内容与 Lark 认证 | `/var/lib/worker-content`（`skills/`、`lark/<config-id>/{config,data}`） | `worker-content` PVC | 保留 | Lark 原生认证目录属窄凭据例外，含该目录的备份必须加密并限制访问 |
| Paseo 运行目录 | `/root/.paseo` | 存量实例：`paseo-home` PVC；新建 Central Bridge 实例（布局 v2）：`emptyDir` | 存量保留原 PVC；v2 随 Pod 重建 | v2 不创建 `paseo-home` PVC；不改变存量实例布局，也不迁移或删除旧卷 |
| 平台凭据与身份 | `<id>-paseo-password`、`<id>-paseo-identity`（`daemon-keypair.json` 与 `server-id`）、`<id>-bridge-tls`、`<id>-omp-models`、`<id>-mcp`、`<id>-lark`、共享 GitHub/Lark/MCP 源 Secret | Kubernetes Secret | 保留（`bridge-tls` 按 Pod UID 重签） | 唯一密钥与稳定身份真源，独立于 `/root/.paseo` 备份与恢复；绝不复制到普通 PVC、日志或仓库 |
| 平台 MCP 内存配置 | `/run/platform-mcp` | memory `emptyDir` | 不直接保留，启动时由实例 Secret + 基底重建 | 原生 `config.toml`/`mcp.json` 链接到此；原地手改不会回写 PVC 基底 |
| 程序资产与系统工具 | `/opt/agents/{codex,omp}`、`/opt/agent-runtime`、`/opt/paseo-terminal`、`/opt/paseo-worker-assets`、`/opt/managed-{github,lark}` | 镜像 / 只读 `image` 卷 / init `emptyDir` | 不属于持久数据，随 Pod 与固定组合重建 | 非持久化路径上手装的 `apt`/全局工具不保证跨 Pod 保留 |

---

## 一体式退役与受支持恢复

一体式 `codex-worker` 的事实登记、维护转换与旧布局 adopt 已退役；缺少固定拆分组合的历史记录明确报需维护，禁止通过补默认镜像、空卷或新身份伪造恢复。

## 灾难恢复：DB 丢失后的存量 worker 重新登记（`--adopt-worker`）

当 CP SQLite PVC 丢失且无一致备份可用、但集群中存量拆分组合 Worker 对象仍在时，使用 `--adopt-worker` **只读校验集群对象并登记待映射事实**（不修改集群对象，不恢复 owner 或已受理 catalog，退出成功不等于恢复完成）：

1. 冻结普通用户入口、停止 CP 服务并备份恢复工作库；优先从可信备份恢复稳定账号（含管理员绑定）与来源元数据，保留原 ID。
2. 在挂载目标 `CONTROL_PLANE_DB` 且具原 Kubernetes 配置的离线维护环境执行：
   ```bash
   control-plane --adopt-worker <container-id>
   ```
   受支持拆分组合会逐项校验 owned Deployment/Service/PVC、稳定身份与 running worker 的 owned IPC Secret；无标记的 Deployment 仅按完整旧 PVC 布局纳管，布局 v2 必须同时具备 Deployment 显式标记 `agentplatform.io/storage-layout-version: "2"`、真实 Bridge 拓扑、专属 `/root/.paseo` `emptyDir` 与独立只读身份投影，标记矛盾或缺失均拒绝登记；含 OMP、MCP、Lark 等无法从现场证明接受快照的装配事实仍拒绝普通 adopt，须恢复原 CP DB 备份。
   > **CP 兼容边界**：只要库中或集群中存在 `storageLayoutVersion: "2"` 实例，**不得直接回退至不识别 v2 布局的旧版 CP**（旧 CP 会按缺 `paseo-home` PVC 拒绝恢复或误判状态）；`<id>-paseo-identity` 独立于 `.paseo` 目录持久化，备份与恢复必须单独保全该 Secret。
3. 运行 `control-plane resources-inventory --db "$CONTROL_PLANE_DB"`，按[账号与资源归属运维](accounts-and-access.md#多用户资源迁移与独立直连密码)核验原 ConfigMap 中的 `config.toml` / `model-catalog.json` 并准备 owner 映射文件（不含 Secret 值）。
4. 离线执行 `control-plane resources-migrate --db "$CONTROL_PLANE_DB" --mapping <mapping.json>`。映射全部完成后再启动 CP，核对所有者读取、固定投影、独立密码与 PVC/身份连续性后再开放普通用户。
