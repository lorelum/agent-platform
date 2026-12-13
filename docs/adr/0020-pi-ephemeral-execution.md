# ADR 0020: Pi 临时执行的信任、授权与收集边界

- **状态**：Accepted

## 背景与约束

一次临时执行需要把调用方输入交给不可信任务代码，并最终取得可验证产物。任务可以读取自己的模型调用令牌、创建任意后代进程并写工作目录，不能被信任来报告终止或筛选自己的产物。

执行必须有受理时固定的镜像、输入、授权和资源预算。CP 离线不能恢复模型额度或让任务无限运行；失败收集不能自动重跑付费调用。链式阶段属于调用方编排，不成为平台内部工作流。

## 替代方案与取舍

| 方案 | 收益 | 代价与结论 |
|---|---|---|
| 将任务交给常驻 worker | 复用现存程序和卷 | 混合信任、数据及生命周期，任务不能获得常驻环境权限 |
| 任务自行上传产物并报告退出 | 运行组件少 | 不可信任务可伪造结束、遗漏或替换文件，不能满足收集边界 |
| 独立任务 Pod 与可信 collector | 分离运行、终止与交付事实 | 采用；接受同 Pod 网络/进程共享及最小特权收集器的残余风险 |

两 Pod 配合每执行 PVC 可进一步分离，但 local-path 无硬容量保证，且增加卷与调度协调。当前采用有界 emptyDir、kubelet 终止事实和签名收集协议，不把它描述为对恶意任务的完全隔离。

## 决策

### 1. 信任边界

- **单一 CP、单管理域。** 新增执行凭据，与 `CONTROL_PLANE_TOKEN` 分开，只能调用执行 API。幂等作用域用配置里绑定该凭据的固定调用方 ID，不用 token 值或 hash。当前只配一个执行凭据。
- **可信与不可信。** 可信：CP、收集器（CP 镜像的子命令）、网关。不可信：任务代码、Pi 及其工具进程、任务环境镜像的内容。
- **专用执行命名空间。** 由部署方的外部 GitOps / 静态清单管理：PSA `baseline`、ResourceQuota、默认拒绝的 NetworkPolicy、不挂载 SA token。不用 `restricted`，因为它只允许加回 `NET_BIND_SERVICE`，而收集器需要 `KILL` 与 `DAC_OVERRIDE`；`restricted` 的其余要求由 CP 渲染的 Pod spec 显式满足（见决策 5）。CP 在该命名空间只增加两类权限：pods 的 create/get/list/watch/delete，secrets 的 create/get/delete。不授予 exec，不改 `agents` 的现有权限。

### 2. 执行单元

- 一个 execution 对应一次有界 Pi CLI 调用（`--print --mode json`），不设 attempt/stage 状态。
- **staged 通过链式 execution 支持。** 阶段编排归调用方。
  - Pi session 目录作为产物交付。下一次 execution 可以把上一次的 workspace 和 session 作为输入。
  - 输入由 `inputs` 容器解包到固定路径 `/workspace`、`/session`（决策 5）；wrapper 不解包、不校验输入，只负责生成模型配置、复制预装依赖、启动 Pi（带 `--session`）。
  - 阶段调度、checkpoint 判定和阶段输入都归 benchmark。平台不关联两次 execution。
- **输入。** 包括：
  - workspace 包、提示文件；
  - skill/extension 文件，只读挂载在 workspace 外；
  - runtime card，放在 workspace 外；
  - 白名单内的 Pi 参数、协议/模型和各项限制。
  - 拒绝：任意 manifest、镜像引用、宿主路径、启动 shell。
- **treatment 保密范围。** 本地实测（Pi 1.1.0，门槛原型）：session 文件和 `--mode json` 事件流都会原样记录包含 runtime card 的 system 消息。因此：
  - 保证 runtime card 不写入 workspace，也不进入候选文件包；
  - 事件流和 session 产物会包含它，只交还给提供它的调用方，盲评前由调用方剔除；
  - 链式 staged 把 session 作为下一次输入时，卡片随会话一起进入，符合同会话语义；
  - 不保证对工具进程保密，与 benchmark 现状一致。需要更强隔离时另行对齐。

### 3. 环境归属

- **运行时镜像归平台**：Node 24、依赖锁固定的 Pi 与 wrapper，由 AP CI 构建，发布线遵循 ADR 0016。升级 Pi 即发布新运行时镜像；execution 受理时固定当时的运行时 digest。
- **任务环境镜像归调用方**：在调用方自己的隔离 CI 中构建，带工具链和预装依赖，准备过程不带模型或管理凭据。benchmark 已有 formal 镜像流水线。
- **不构建合并镜像。** Pod 以任务环境镜像作为主容器。Kubernetes 用只读 `image` 卷将固定运行时 digest 的 `rt` 子目录挂到 `/rt`。准入和执行复用节点镜像缓存，省去每 Pod 的运行时复制。wrapper 生成指向网关执行入口的 Pi 模型配置。
- **环境登记。** 用管理凭据登记 `name → digest`，限定 registry 前缀。准入条件：
  - 镜像平台为 `linux/amd64`，与节点一致；
  - glibc 基线：运行时按 glibc 构建，musl（如 alpine）镜像不支持；
  - 存在 `bash`，可以非 root 运行。
  - CP 读取镜像 manifest 核对平台，再起一个无网络、无凭据的准入 Pod，在任务环境镜像中使用与执行相同的运行时挂载，执行 `node --version`、`pi --version` 和 `bash -c true`。任一失败都拒绝登记。
- **准入按组合记录。** 准入结果以（环境 digest，运行时 digest）为单位记录。execution 受理时，如果当前运行时与该环境的组合尚未通过准入，就拒绝执行。升级 Pi 后，须先对新组合重新准入，不在未验证的组合上跑付费执行。
- **固定与安装。** execution 引用环境名，受理时固定两个 digest，之后不随新的登记或 `framework_images` 变化。登记和执行都不运行安装脚本；执行网络只开放模型出口。
- **预装依赖接入 workspace。** 镜像里预装的依赖不能直接用：放在 `/workspace` 会被挂载的卷盖住；放在别处时，Node/bun 按 workspace 目录查找模块，而 `NODE_PATH` 对 ESM 和 bun 基本不生效。做法：
  - 环境登记时声明依赖映射：镜像内的绝对路径 → workspace 内的相对路径，例如 `/opt/deps/app/node_modules → app/node_modules`。
  - wrapper 在启动 Pi 前把它们复制到 workspace。用复制而不用链接：镜像根文件系统是只读的，而构建工具会写 `node_modules/.cache`、`.vite` 等目录。这与 benchmark profile runner 现在把 staging 的 `node_modules` 复制进工作区的做法一致（`profile-diagnostic-runner.ts`）。
  - 映射的目标路径始终不进入候选产物；复制占用计入工作卷的 sizeLimit。
  - benchmark 现在每次执行的 `bun install` 移到环境构建，产出放在声明的镜像路径下。

### 4. 执行授权生命周期

网关如何校验见 ADR 0021。

- **签发。** CP 在受理后、创建 Pod 前生成随机不透明令牌（≥256 bit），连同以下限制通过网关管理面登记：execution ID、协议/模型集合、请求数上限、并发上限、绝对到期时间。
  - 登记失败则 execution 失败，不创建 Pod。
  - CP 只保存令牌摘要。令牌通过每执行一个的 Secret 交给任务容器，任务可以读到。
- **校验。** 网关逐请求本地校验，不回调 CP。CP 离线不影响在途执行。
- **失效。** 三种情况：到期（等于 execution 整体 deadline）；CP 在终止或取消后撤销（幂等）；网关进程重启（登记只在内存里）。
- **状态丢失。**
  - 网关重启后旧令牌全部失效。网关每次启动生成随机实例 ID，登记响应里会带上；CP 记录这个 ID，并在 reconcile 中核对。发现变化时，把在途 execution 标记为 `authorization_lost`（属于基础设施失败，与模型失败分开表达），并停止其 Pod。不重新登记、不重签、不自动重跑。
  - CP 重启不影响已登记的令牌；恢复后按 DB 对已到终态的 execution 补做撤销。
- **不用签名令牌，也不建持久计数账本。** 签名令牌在网关重启后仍然有效，但计数归零，违反「不恢复额度」。

### 5. 运行、收集与交付：单 Pod，两个 init 加两个普通容器

- **Pod 组成**：
  1. init `runtime`：以任务 UID 创建工作卷和 scratch 的固定挂载目录。
  2. init `inputs`：CP 镜像的子命令。在 Pod IP 上监听，等待 CP 推送输入包，按输入限制校验后解包到 workspace、session 和输入卷，然后退出。这一步任务还没有启动。
  3. 普通容器 `task`：任务环境镜像，由 wrapper 启动 Pi，stdout/stderr 写入日志卷。
  4. 普通容器 `collector`：CP 镜像的子命令，只读挂载工作卷，一直运行到 CP 确认拉取完成才退出。
  - 收集密钥只挂载到 `inputs` 和 `collector`；模型令牌的 Secret 只挂载到 `task`。
  - 工作卷是带 sizeLimit 的 emptyDir。`shareProcessNamespace: true` 只是为了让 `collector` 能停止任务进程。
  - 不用 native sidecar：所有普通容器退出后，kubelet 会终止 sidecar，任务退出后就没有可靠的收集窗口。
- **安全上下文。** `runtime`、`inputs`、`task` 非 root。`collector` 以 UID 0 运行：它要对任务 UID 的进程发信号，并读取任务写下的受限文件，非 root 在 PSA 与 `no_new_privs` 下不能依靠容器 cap 拿到 `KILL`。全部容器：`allowPrivilegeEscalation: false`、seccomp `RuntimeDefault`、只读根文件系统、drop ALL；只有 `collector` 加回 `KILL` 与 `DAC_OVERRIDE`。这些由 CP 渲染，并有测试钉住。
- **可写目录。** 只读根文件系统下，`task` 的 HOME（含 `~/.cache`）、`PI_CODING_AGENT_DIR` 和 `/tmp` 由单独的 emptyDir 提供，计入同一个大小上限。这些目录不进入产物，产物只包括声明的候选目录、session 和日志。
- **终止事实。** 以 kubelet 上报的 `task` 容器状态为准：退出码、信号、OOMKilled。wrapper 记录的 Pi 退出码只是标明来源的补充；Pi 退出 0 不代表任务成功。
- **停止。**
  - 取消或 Pi 期限到达时，CP 调用 `collector` 的 stop：对任务 UID 的全部进程发 SIGKILL，再通过 kubelet 状态确认 `task` 已终止。
  - Pod `activeDeadlineSeconds` 是总兜底，覆盖 CP 离线以及 `collector` 不退出的情况；一旦触发，产物不可用。
- **通信。** 只有一个方向：CP → Pod，包括推送输入、调用 stop/collect、拉取产物。执行命名空间不能主动访问 CP；NetworkPolicy 只允许 CP 进入该端口。
  - 每个请求和响应都用收集密钥做 HMAC 认证。
  - 任务共享网络命名空间，可能抢占 `collector` 的端口，但读不到密钥，所以抢占只会让收集失败（记为产物不可用），不能伪造产物。
  - collect 要求 CP 通过 kubelet 确认 `task` 已终止，且 collector 确认任务 UID 下无存活进程，否则返回 409。stop 不受此限制。
- **收集。** CP 确认 `task` 终止后调用 `collector`：
  - 只遍历声明的候选目录、session 目录和日志，排除依赖映射的目标路径；
  - 只收常规文件和目录，拒绝符号链接和特殊文件；
  - 限制路径、数量、单文件大小和总大小，超限直接失败，不截断；
  - 生成清单和单个 tar.gz。CP 拉取、计算摘要并写入产物卷后，通知 `collector` 退出，再删除 Pod 和 Secret。
- **存储。** 输入包和产物都放在 CP 挂载的独立 PVC 上，由部署方静态清单管理，不与 SQLite PVC 共用。local-path 不强制容量，所以 CP 自己记账：已存数据加上已受理 execution 的最大输入/产物预留，超出就拒绝新 execution。
- **不选两 Pod + 每执行 PVC。** 它的隔离更直接，但在 local-path 下 PVC 不限容量，工作区可能写满节点磁盘。

### 6. CP 与 Pod 内组件的版本兼容

`inputs` 和 `collector` 使用 Pod 创建时 CP 镜像的 digest，CP 升级后在途 Pod 仍是旧版本。

- CP 与这两个组件之间的协议请求带版本字段。当前只实现一个版本，遇到未知版本直接拒绝，不做版本协商。
- 出现第二个版本时，再二选一：保持新 CP 兼容旧版本；或先停止受理并排空在途 execution，再升级 CP（写入运维手册）。

### 7. 保留、幂等与重启

- 提供启动、查询、取消、取回四个操作。不设 ack，下载不续期。
- 产物和记录分别按契约规定的服务端固定期限删除。过期、收集失败、Pod 丢失分别表达；调用方离线超过期限即丢失产物，不重跑。
- **幂等。** 以「调用方 ID + Idempotency-Key + 规范化请求摘要」识别。内容冲突返回 409；记录保留期内的重复请求返回同一个 execution。
- **先登记、后创建。** 先在 DB 登记，再用稳定名称创建资源。创建回复丢失时按名称和 UID 核验已有对象。Pod 丢失记为 lost，不重建。CP 离线时由 `activeDeadlineSeconds` 停止 Pod，物理删除等 CP 恢复后再做。
- **容量。** 由 CP 准入（并发 execution 数、产物预留）和命名空间 ResourceQuota 共同限制。超限直接拒绝，不排队，不挤占 `agents` 中的 worker。

## 代价 / 残余风险

- **CP 完整失守**：攻击者能读 `agents` 中的全部 Secret（包括网关 Secret 和上游 key），能操作全部 worker 和执行命名空间。执行命名空间只隔离任务，不隔离 CP。
- **模型调用消耗**：任务可以在授权范围内任意消耗模型调用。请求数不是金额预算；共享上游的余额或限流仍可能影响 Codex。
- **PSA 降为 `baseline`**：命名空间准入比 `restricted` 宽，加固依赖 CP 渲染的 Pod spec。只有 CP 能在该命名空间创建 Pod，所以这只在 CP 失守时扩大影响面。
- **共享进程命名空间**：任务能看到 `collector` 的进程。阻止 signal、ptrace 和读取 `/proc/<pid>/root` 依赖 UID 隔离。
- **DNS 出口**：执行 Pod 只放行网关和集群 DNS，但仍可能通过集群 DNS 递归查询以隧道方式带出数据。这不影响额度控制，但「执行 Pod 不能访问公网」只对 TCP 直连成立。
- **收集器以 root 运行**：它解析任务写下的文件，处在特权进程中。只在任务终止后读取、拒绝符号链接与特殊文件、限制大小及最小能力降低风险，但不能消除特权解析攻击面。
- **网关重启**会让在途 execution 失败，标记为 `authorization_lost`。
- **产物不耐久**：节点或卷丢失后不恢复。


## 真源与证据边界

当前调用字段和保留期限以 `contracts/http/control-plane.yaml` 为准；生命周期、准入与签名通信以 `internal/controlplane/execution/` 为准，Pi 原生参数归 `internal/controlplane/native/pi/`，Pod 构造归 `internal/controlplane/adapters/kubernetes/`。本文状态不表示真实集群或调用方镜像已经验收；运行证据与操作步骤分别归验收记录及运维手册。
