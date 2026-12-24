# ADR 0038: 临时隔离沙箱域（AP Sandbox）的信任、协议与交付边界

- **状态**：Proposed（关联总体设计 [#576](https://github.com/lorelum/agent-platform/issues/576) 与切片 A1 [#577](https://github.com/lorelum/agent-platform/issues/577)；尚未经维护者明确批准，不标 `Accepted`）
- **关联范围**：`internal/controlplane/sandbox/`、`cmd/ap-sandbox-daemon/`、`internal/controlplane/adapters/{httpapi,sqlite,kubernetes}/`、`contracts/sandbox/`

## 决策摘要

新建独立的临时隔离沙箱运行域（AP Sandbox），采用「一沙箱一临时 Pod + 单容器静态守护进程 `ap-sandbox-daemon` + 纯在线现场交付」模型，服务外部评测程序与本地 Agent/CLI，用以逐步替代固定 Pi 单次执行的旧 `execution` 域（[ADR 0020](./0020-pi-ephemeral-execution.md) 在新旧并存期继续有效，待切片 D 实际退场时再同步状态）。控制面（CP）拥有 Caller 归属、固定模板快照、预算队列、三类操作键占位与回收真源；Kubernetes 拥有 Pod 身份与容器生死事实；`ap-sandbox-daemon` 通过独立于 Worker Bridge 的实例级 mTLS 接受控制，在同容器单 UID 内管理工作卷上传/导出、单前台串行命令及现场回执，其回报结果显式标为 `source=sandbox`、不宣称独立防篡改审计。明确不复用旧 `/v1/executions`、不使用 K8s 原生 `pods/exec`、不在 CP 持久化文件或原始 `stdin`，也不在首期承接恶意多租户负载。

## 背景与关键约束

旧 Pi 执行域（[ADR 0020](./0020-pi-ephemeral-execution.md)）将单次执行硬编码为 `pi --print --mode json`、只读注入 Node/Pi 运行时、预装依赖映射以及特权 `collector` 整包 24 小时产物留存。当实验需要在同一未销毁现场内连续准备依赖、执行任意 Agent CLI、按轮次增量观察日志并定向导出候选材料时，继续给旧执行域打补丁会持续扩大平台与特定 Agent 格式的耦合。

新运行域必须同时满足五条硬约束：

1. **受控内网定位与证据诚实**：首期面向受控研发/评测团队认可的镜像与脚本，不承接恶意第三方多租户代码；同时绝不能把单容器同 UID 现场自报结果包装为防篡改审计或实验判分。
2. **无循环依赖的实例身份绑定**：Pod UID 和 IP 在创建 Pod 之后才产生，预签证书不能预设它们；CP 重启后必须能凭持久受控信任根无损接回运行中的原 Pod，并拒绝同名不同 UID 或复用 IP 的错连。
3. **无网独立运行与独立域隔离**：切片 A 的 `network=none` 沙箱在无网关环境下必须可冷启动与运行，不复用旧 `ExecutionToken` 启动守卫，也不得侵入常驻 Worker 命名空间、凭据根或 K8s 限流配额。
4. **不可重放语义与断线可找回**：CP 故意不落盘上传文件、原始 `stdin`、敏感环境变量与完整命令正文；客户端在丢回执后必须仅凭客户端预留键做只读 GET 找回，明确区分已受理、未启动、未知与现场丢失，严禁盲目重放。
5. **非特权防误操作与可靠回收**：遵循 PSA `restricted` 与 `restartPolicy: Never`，消除旧特权 UID 0 `collector`；CP 与 daemon 间的空闲超时与在途操作不得互相踩踏，回收必须确认匹配 UID 的 Pod 消失后再删 Secret 并只释放一次预算。

## 架构方案与职责边界

```text
评测程序 / ap-sandbox CLI
  │  专用 Caller Bearer（独立于管理 Token / 用户 Cookie / 旧 ExecutionToken）
  ▼
CP HTTP + controlplane/sandbox（SQLite 单库追加迁移 + 独立 K8s 限流预算）
  │  独立 Sandbox 信任根 mTLS :4701（预签 sandboxId 实例叶证书 + 每请求校验 Pod UID / 协议版本）
  ▼
独立执行命名空间 Pod（PSA restricted / restartPolicy: Never / 单容器非 root PID 1）
  └─ ap-sandbox-daemon（/opt/ap 只读，/run/ap-daemon 控制状态，/work 单卷含 .staging）
```

| 组件 / 所有者 | 负责（拥有什么真源与规则） | 明确不负责（非目标边界） |
|---|---|---|
| `controlplane/sandbox` | Caller 归属与隔离、固定模板与资源档快照、三类操作键占位/指纹、有界队列与预算账本、单现场单写者生命周期、停止意图与回收核对 | 保存上传/导出文件字节、保存原始 `stdin`/敏感 `env`、解析 Agent CLI 格式、实验判分或内置编排器 |
| `controlplane/adapters/kubernetes`（Sandbox 适配器） | 独立 Sandbox 证书签发与受控 Secret 读取、独立执行命名空间 Pod/Secret 渲染与单一定型 daemon 布局、按稳定名/归属核对对象及按 UID 前置条件删除、独立创建/清理限流预算 | 决定业务配额或重试策略、复用常驻 Worker Bridge CA/限流器、授予通用 `pods/exec` 权限 |
| Kubernetes / kubelet | Pod 调度、Pod UID 与 IP 分配、容器生命周期与退出状态（`OOMKilled`、`activeDeadlineSeconds` 兜底） | 证明单条子命令语义通过或无残余业务状态 |
| `cmd/ap-sandbox-daemon` | Linux 静态 Go PID 1、实例 mTLS 鉴权与 Downward API UID/协议版本核对、单活动互斥锁与原子条件空闲封锁、`/work` 同卷原子上传与带完成清单的稳定导出、单前台串行 Exec 与进程组/孤儿回收、本地绝对截止与 `/run/ap-daemon` 现场回执 | 决定跨实例权限、跨 Exec 保留后台守护进程、替代外部 Verifier 做防篡改审计 |
| 调用方（评测程序 / `ap-sandbox` CLI / 外部 Verifier） | 请求前生成并留存三类键、校验下载清单与摘要并本地原子落盘后显式 `DELETE`、候选树还原与独立判分 | 直连 Pod IP、绕过 CP 维护服务端状态 |

## 关键设计选择与权衡

- **新建独立 Sandbox 运行域（不扩展旧 `execution`）**：旧域从准入、依赖映射到收集协议全部绑定单次 Pi 调用；新建独立域可在不破坏旧 Pi 在途排空与清理回路的前提下，从第一天建立 `callerId` 隔离、无网冷启动与多操作模型。代价是新旧并存期仓库内存在两套临时执行代码，直至切片 D 排空并移除旧域。
- **一沙箱一临时 Pod + 单容器非 root PID 1**：采用独立 Pod 配合 `restartPolicy: Never` 与 `restricted` 安全上下文，避免常驻大 Pod 嵌套 OverlayFS/cgroup 的权限放宽和运维复杂度，同时去掉旧 UID 0 `collector` 的特权解析面。代价是冷启动受 Pod 调度与镜像拉取耗时影响，且单容器同 UID 决定了 daemon 无法防御同容器内的恶意工作负载（结果明确标为 `source=sandbox`）。
- **静态 Go `ap-sandbox-daemon` 替代 K8s 原生 `pods/exec`**：`pods/exec` 缺少稳定的 `execId` 去重、单活动互斥、原子条件空闲封锁、字节偏移分流日志和同卷原子文件发布，且需要向 CP 授予过宽的 `pods/exec` RBAC 权限。维护版本化静态 Go daemon 换取清晰的命令身份、清场与文件边界；代价是增加一个独立镜像构建与版本升级面。
- **纯在线现场交付（相对旧 24h 产物留存）**：`exec` 结束不隐式销毁沙箱，由调用方在现场存活期间按确定 ID 流式拉取日志与带完成清单的导出归档，本地校验并原子落盘后再显式 `DELETE`；Pod 回收后 `emptyDir` 即消失，CP 仅保留终态元数据与已确认回执。省去 CP 侧产物卷容量记账、整包收集脆弱性与对象存储依赖；代价是调用方必须在截止前完成本地落盘，断联超期将丢失在线文件且不自动重跑。
- **实例级 mTLS + 独立持久信任根 + Downward API UID 核对**：参考 [ADR 0036](./0036-worker-bridge-mtls-and-terminal.md) 的受控 Secret 信任根范式，但与 Worker Bridge 的 CA、证书与权限完全隔离。CP 在建 Pod 前按不可复用的 `sandboxId` 签发实例服务端叶证书（SPIFFE URI `spiffe://agent-platform/sandbox/instance/<sandboxId>`，SNI `<sandboxId>.sandbox.ap.internal`），无需预知 Pod IP 或 Pod UID；daemon 启动时经 Downward API 读取自身 Pod UID，并在就绪握手及每次请求中双向核对 `sandboxId`、Pod UID 与协议版本。CP 客户端私钥永不进入任务 Pod。代价是每沙箱需额外管理一个短期实例 Secret；同时诚实界定：同 UID 进程理论上可读本实例挂载凭据，握手证明的是实例绑定与防错连，不是硬件级远程证明。
- **三类客户端操作键只读 GET 找回 + Exec 同步受理**：创建走持久队列（`queued`），而 Exec 不建持久化命令队列（CP 不保存原始 `stdin` 与敏感环境）。CP 落最小意图后同步等待 daemon 确认登记再返回 `execId`；丢回执时调用方仅凭客户端预留键走只读 GET 查回原 ID 或上传回执，不重传文件、不重输 `stdin`、不重放副作用。
- **daemon 原子条件空闲封锁与单活动互斥**：上传、稳定导出与 Exec 共用 daemon 短临界区登记的单活动槽（不跨 I/O 持锁，冲突直接返回 `busy`，不在 daemon 内排第二层队列）。空闲回收由 daemon 在同一原子判断中核对「无活动且空闲已到」后立即封锁新操作并回报 `idle_timeout`，消除 CP 凭过期时间戳误删在途大上传的竞态。

### 替代方案对比

| 方案 | 实际收益 | 代价 / 未采用或采用理由 |
|---|---|---|
| **独立 Sandbox 域 + 一沙箱一 Pod + 静态 daemon + 在线交付** | 职责清晰、符合 PSA `restricted`、无需 CP 产物存储与 `pods/exec` 宽权限、原生支持多轮操作与断流重试 | **采用**：接受 Pod 冷启耗时、单容器同 UID 信任上限（`source=sandbox`）及调用方需在截止前自行落盘 |
| 扩展旧 Pi 执行域增加 Codex 白名单 | 短期改动面小 | 未采用：单次 `ap-run`、依赖映射、特权 `collector` 与 32 MiB 整包收集焊死在旧模型中，无法承接多轮与任意 Agent |
| 直接用 K8s `pods/exec` 执行命令与传输 | 省去 daemon 二进制与内部协议 | 未采用：缺乏 `execId` 去重、单活动互斥、原子空闲封锁与可验证流式导出，且放大 CP RBAC 风险 |
| 常驻大 Pod 嵌套 OverlayFS / Cgroup 多任务复用 | 规避 Pod 启动延迟 | 未采用：违背零闲置 Pod 原则，嵌套挂载与 cgroup 委托需放宽容器权限，隔离与排障成本不可控 |
| 首期强上双容器防篡改收集器或 gVisor 多租户 | 提升单集群内不可信代码防护 | 延后：首期定位受控内网回归且外部独立 Verifier 已隔离判分；待目标集群节点能力与恶意负载需求明确后再评估 |

## 不变量、安全与恢复边界

- **信任与隔离**：
  - 专用 Sandbox Caller Bearer 独立于管理 Token、浏览器 Cookie 与旧 `ExecutionToken`；`callerId` 仅由服务端凭据映射决定，密钥轮换不改变归属与幂等域。
  - 跨 Caller 访问任意 `sandboxId`、三类操作键或子资源，与资源不存在返回完全相同的 `404` 和错误结构，不泄露存在性；列表查询先按 `callerId` 过滤再分页；`403` 仅用于不泄露他人资源存在性的能力/模板拒绝。
  - 上游模型 Key、CP 管理密钥、Caller API Key、CP 客户端私钥、用户 GitHub/Lark 凭据与 K8s SA Token 绝不进入沙箱 Pod；普通用户 `env` 禁止覆盖 `AP_*` 保留键；切片 A 仅允许 `network=none`，拒绝模型与 `injectGateway` 请求。
  - 冻结单一 daemon 部署布局（由 A2 在目标节点实测一次确定 `ImageVolume` 直启或受信任 init 复制至只读卷），不并行维护两套运行路径；`/opt/ap` 只读、`/run/ap-daemon` 独立、`/work` 单卷含 `.staging` 且不预建 `/work/workspace`，文件 API 严禁暴露上述内部路径、`$HOME`、凭据卷、`/proc` 与容器根。
- **一致性与并发**：
  - 同一 Sandbox 由单写者串行推进外部资源创建与补偿；独立清理池仅用于跨 Sandbox 的清理容量隔离；K8s 创建与清理使用独立于常驻 Worker 的限流预算。
  - 三类键在各自作用域内由数据库唯一约束原子占位，同键异参返回 `409`；`create` 优先查旧记录再解析新模板，不受模板更新影响，且切片 A 的固定模板受理与查回不访问外部 Registry。
  - 建 Secret、建 Pod 前先落持久化发起意图，返回后复核停止意图；已取消或超期时迟到成功直接转清理，绝不发布 `ready`。
  - daemon 单活动槽覆盖「上传接收→原子提交/失败」「稳定导出清单→流结束」「Exec 启动→进程组清场」全过程，稳定导出期间禁止所有 Exec。
- **状态分层与失败语义**：
  - 明确分离以下不可互相推导的事实：`queued` ≠ 占运行槽；Pod `Running` ≠ mTLS/UID/协议 `ready`；`DELETE` 已受理（`terminating`）≠ 已回收（`terminated`）；本地等待超时 ≠ 远端命令超时；命令 `exitCode=0` ≠ 评测通过；HTTP `200`/EOF/`Content-Length` ≠ 完整下载交付（必须核验流末尾完成清单与摘要）。
  - 外部创建结果严格区分 `never_started`、`rejected`、`succeeded` 与 `unknown`；单次 `NotFound` 不能排除迟到创建，同名异 UID 对象绝不删除或接管。
  - Exec 派发回执丢失或中断时记为 `starting`/`unknown`（绝不冒充 `running`），立即封锁同沙箱后续写操作并在有限窗口内向原 Pod UID 核对（仅在 daemon 原子登记缺失墓碑 `fence-absent` 后方可确证 `not_started`）；超时仍不明则带明确原因终止并回收现场，绝不在新 Pod 自动重放。
  - 确认空闲回收仅在收到 daemon 原子封锁回执后触发；忙、未到期、超时或失联均不得视为空闲封锁成功；只读状态与握手探测不延寿。
  - 切片 A 拒绝模型能力（`422 SANDBOX_MODEL_CAPABILITY_DISABLED`）与切片 B 网关不可达（`503 SANDBOX_GATEWAY_UNAVAILABLE`）语义严格分离，均不静默降级为 `none`。
- **恢复与保留边界**：
  - CP 重启后从 SQLite 与受控 TLS Secret 重建在途意图、预算占用与清理责任，按原 `sandboxId` 与 Pod UID 接回在线现场；不自动重建丢失的 Pod。
  - 活动资源及任何未清理义务（Pod、Secret、后续切片的撤权待办）永不随 TTL 过期；终态清理完成后元数据与三类键保留 24 小时，过期物理清理后 GET 返回 `404`（不保留永久墓碑），客户端绝不得把过期、未知或未命中当作可自动重发的依据。
  - CP 与 daemon 显式校验协议主版本（`v1`），遇到不兼容版本直接拒绝；协议不兼容升级须采用双版本兼容或先停受理并排空在途实例；SQLite 仅追加迁移，不对运行库执行 `goose down`。

## 代价、局限与重新评估条件

- **已接受代价**：
  - 每沙箱独立 Pod 与短期实例 Secret 带来冷启开销与 K8s API 写入量，且 `emptyDir` 共享节点临时盘预算，节点盘压或 OOM 会使尚未拉取的在线日志与文件丢失。
  - 单容器同 UID 模型下，工作负载理论上可接触同进程用户可见资源，仅适合受控团队内网负载，不能代替独立防篡改审计。
  - 跨 Exec 保留工作区、`HOME` 与会话文件，但不承诺保留后台常驻子进程（如检索服务或 LSP）；若进程组清场无法确认干净，须直接回收整台沙箱。
  - 切片 A1 先在 `contracts/sandbox/` 维护离线 HTTP 暂存合同与正反例，随 A3/A4/A5 Handler 实现分批移入 `contracts/http/control-plane.yaml` 并同步删除暂存重复字段，期间需维护者按契约边界严格核对。
- **重新评估条件**：
  - 业务需要承接不可信第三方多租户代码、未知外部 PR 或要求集群内防篡改收集与判分时，重新评估双容器隔离、独立 Verifier 拓扑或强隔离运行时（如 gVisor/Kata）。
  - 实测高并发批处理中 Pod 启停成为主要瓶颈，或高频大数据集上传/长周期产物留存导致纯在线交付成本过高时，重新评估池化预热、共享只读资产卷或有界对象存储。
  - 需要跨轮保留受管后台守护进程（如常驻检索或 LSP）时，重新评估进程生命周期与清场模型。

## 关联真源

- 总体设计与切片子议题：[#576](https://github.com/lorelum/agent-platform/issues/576)、A1 [#577](https://github.com/lorelum/agent-platform/issues/577)、A2 [#578](https://github.com/lorelum/agent-platform/issues/578)、A3 [#579](https://github.com/lorelum/agent-platform/issues/579)
- 契约真源：[Sandbox 契约导航](../../contracts/sandbox/README.md)、[CP ↔ daemon 协议 v1](../../contracts/sandbox/daemon/v1/protocol.md)、[切片 A 公开 HTTP 暂存合同](../../contracts/sandbox/http/slice-a-staging.md)、[切片 A 正反例与故障收敛](../../contracts/sandbox/http/slice-a-examples.md)（A3/A4/A5 落地后公开字段移交 [control-plane.yaml](../../contracts/http/control-plane.yaml)）
- 关联既有 ADR：[ADR 0020（旧 Pi 临时执行，并存期仍适用）](./0020-pi-ephemeral-execution.md)、[ADR 0033（领域边界总纲）](./0033-domain-ownership-and-controlplane.md)、[ADR 0036（Worker Bridge mTLS 范式对照）](./0036-worker-bridge-mtls-and-terminal.md)
