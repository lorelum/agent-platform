# ADR 0020: Pi 临时执行——信任边界、执行授权生命周期与运行/收集/交付分阶段

- **状态**：Proposed（「验证门槛」通过前不进入实现）
- **日期**：2026-10-08
- **关联**：#234（产品边界与 ADR 分工）、#232（调研与原型证据）；ADR 0008、0016、0018；ADR 0021（网关落实本 ADR 的授权语义）；`lorelum/lorelum-benchmark@1c288d3`
- **取代**：部分取代 ADR 0018「CP 不承担无人值守执行与结果交付」的职责边界；会话治理退役、IPC v2、worker wake 不变。

## 背景

ADR 0018 把「CP 承担无人值守执行、交付结果或跨进程执行恢复」列为重新立项条件。#234 确认 benchmark 是首个消费者，CP 需新增这类职责。

首批消费者事实（benchmark `1c288d3`）：

- **运行时**：Pi 0.85.1 / Node 24.21.0 / Bun 1.4.2。`Dockerfile.formal-pi` 由 benchmark CI 构建，合并了 Pi、Bun 和 Playwright Chromium。
- **调用**：都是一次性 `pi --print [--mode json]`。skill 通过 `--skill` 交付，extension 通过 `--extension` 交付（`checkpoint-stop-extension.ts`、`lorelum-extension.ts`）。
- **staged 有实际消费**：#197/#201（同会话三节点，9 次）和 #192（两阶段，15 次）都是多次 CLI 调用，共享 `--session-dir`/`--session`；阶段之间由 harness 交付新提示和 runtime card。
- **treatment**：practice-card 通过 `--append-system-prompt` 交付，内容是 workspace 外的文件路径（staged）或 argv 内联文本（profile runner），两种方式 Pi 工具进程都能读到。现有审计只核验卡片没有进入 workspace。
- **环境**：starter 声明 Node 22.19.x，Pi 用 Node 24。profile runner 每次执行前在 staging 跑 `bun install --frozen-lockfile --ignore-scripts`，需要访问包仓库。
- **模型**：只用 `deepseek/deepseek-v4-pro|flash`，Pi provider 为 `api: "openai-completions"`。formal 路径目前把真实 `DEEPSEEK_API_KEY` 传进容器。
- **规模**：单次 200–600 s（#201），9 次合计约 123 万 tokens。formal 环境限制为 2 GiB 内存、256 pids。

平台事实：

- CP 单副本、Recreate、SQLite 单写者（ADR 0008）。唯一的 `CONTROL_PLANE_TOKEN` 就是管理权限。
- CP ServiceAccount 对 `agents` 命名空间的 secrets 有 get/list/watch/create/update/delete 权限（ADR 0011 决策 2）。
- 集群为单节点 RKE2 v1.36，存储用 local-path，不强制 PVC 容量。

## 决策

### 1. 信任边界

- **单一 CP、单管理域。** 新增执行凭据，与 `CONTROL_PLANE_TOKEN` 分开，只能调用执行 API。幂等作用域用配置里绑定该凭据的固定调用方 ID，不用 token 值或 hash。首版只配一个执行凭据。
- **可信与不可信。** 可信：CP、收集器（CP 镜像的子命令）、网关。不可信：任务代码、Pi 及其工具进程、任务环境镜像的内容。
- **专用执行命名空间。** 由 infra-gitops 静态管理：PSA `restricted`、ResourceQuota、默认拒绝的 NetworkPolicy、不挂载 SA token。CP 在该命名空间只增加两类权限：pods 的 create/get/list/watch/delete，secrets 的 create/get/delete。不授予 exec，不改 `agents` 的现有权限。

### 2. 执行单元

- 一个 execution 对应一次有界 Pi CLI 调用（`--print --mode json`），不设 attempt/stage 状态。
- **staged 通过链式 execution 支持。** 这是 #234 要求的显式重新对齐，原因是首批消费者依赖 staged。
  - Pi session 目录作为产物交付。下一次 execution 可以把上一次的 workspace 和 session 作为输入。
  - wrapper 在固定路径 `/workspace`、`/session` 还原这两份输入，再传 `--session`。
  - 阶段调度、checkpoint 判定和阶段输入都归 benchmark。平台不关联两次 execution。
- **输入。** 包括：
  - workspace 包、提示文件；
  - skill/extension 文件，只读挂载在 workspace 外；
  - runtime card，放在 workspace 外，不进入产物；
  - 白名单内的 Pi 参数、协议/模型和各项限制。
  - 拒绝：任意 manifest、镜像引用、宿主路径、启动 shell。
- **treatment 保密范围。** 保证不进入 workspace 和产物；不保证对工具进程保密，与 benchmark 现状一致。需要更强隔离时另行对齐。

### 3. 环境归属

- **运行时镜像归平台**：Pi/Node 运行时加 wrapper，由 AP CI 构建，发布线遵循 ADR 0016。
- **任务环境镜像归调用方**：在调用方自己的隔离 CI 中构建，带工具链和预装依赖，准备过程不带模型或管理凭据。benchmark 已有 formal 镜像流水线。
- **不构建合并镜像。** Pod 以任务环境镜像作主容器；init 容器把自包含的 Node+Pi+wrapper 从运行时镜像复制到 emptyDir，主容器只读挂载后执行。wrapper 生成指向网关执行入口的 Pi 模型配置。
  - 回退方案：如果验证不通过，由调用方基于平台运行时镜像构建合并镜像，但这不成为契约。
- **环境登记。** 用管理凭据登记 `name → digest`，限定 registry 前缀；CP 核验镜像可拉取、以非 root 用户运行。
  - execution 引用环境名，受理时固定 digest，之后不随新的登记或 `framework_images` 变化。
  - 登记和执行都不运行安装脚本；执行网络只开放模型出口。
  - benchmark 现在每次执行的 `bun install` 需移到它的环境构建里。

### 4. 执行授权生命周期

网关如何校验见 ADR 0021。

- **签发。** CP 在受理后、创建 Pod 前生成随机不透明令牌（≥256 bit），连同以下限制通过网关管理面登记：execution ID、协议/模型集合、请求数上限、并发上限、绝对到期时间。
  - 登记失败则 execution 失败，不创建 Pod。
  - CP 只保存令牌摘要。令牌通过每执行一个的 Secret 交给任务容器，任务可以读到。
- **校验。** 网关逐请求本地校验，不回调 CP。CP 离线不影响在途执行。
- **失效。** 三种情况：到期（等于 execution 整体 deadline）；CP 在终止或取消后撤销（幂等）；网关进程重启（登记只在内存里）。
- **状态丢失。**
  - 网关重启后旧令牌全部失效。CP 不重新登记、不重签；在途 execution 以模型错误终止，不自动重跑。
  - CP 重启不影响已登记的令牌；恢复后按 DB 对已到终态的 execution 补做撤销。
- **不用签名令牌，也不建持久计数账本。** 签名令牌在网关重启后仍然有效，但计数归零，违反「不恢复额度」。

### 5. 运行、收集与交付：单 Pod 双容器

- **Pod 组成**，按启动顺序：
  1. init 容器：复制运行时。
  2. 收集器：作为 native sidecar 先启动并占用端口。用 CP 镜像，UID 与任务不同；只读挂载工作卷；只有它挂载每执行的收集密钥；带 CAP_KILL。
  3. 任务容器：任务环境镜像、非 root，由 wrapper 启动 Pi，stdout/stderr 写入日志卷。
  - 工作卷是带 sizeLimit 的 emptyDir。开启 `shareProcessNamespace` 只是为了让收集器能停止任务进程。
- **终止事实。** 以 kubelet 上报的任务容器状态为准：退出码、信号、OOMKilled。wrapper 记录的 Pi 退出码只是标明来源的补充；Pi 退出 0 不代表任务成功。
- **停止。**
  - 取消或 Pi 期限到达时，CP 调收集器的 stop：对任务 UID 的全部进程发 SIGKILL，再通过 kubelet 状态确认任务容器已终止。
  - Pod `activeDeadlineSeconds` 是 CP 离线时的最终兜底；一旦触发，产物不可用。
- **收集。** CP 确认任务容器终止后调用收集器：
  - 只遍历声明的候选目录、session 目录和日志；
  - 只收常规文件和目录，拒绝符号链接和特殊文件；
  - 限制路径、数量、单文件大小和总大小，超限直接失败，不截断；
  - 生成清单和单个 tar.gz。CP 拉取后计算摘要，写入 CP 产物卷，然后删除 Pod 和 Secret。
- **通信。** CP 通过 HTTP 访问收集器所在 Pod IP，NetworkPolicy 只允许 CP 进入该端口；双方用收集密钥认证。任务虽然共享网络命名空间，但读不到密钥，也抢不到已被占用的端口。
- **存储。** CP 挂载独立的产物 PVC，由 infra-gitops 静态管理，不与 SQLite PVC 共用。local-path 不强制容量，所以 CP 自己记账：已存产物加上已受理 execution 的最大产物预留，超出就拒绝新 execution。
- **不选两 Pod + 每执行 PVC。** 它的隔离更直接，但在 local-path 下 PVC 不限容量，工作区可能写满节点磁盘。

### 6. 保留、幂等与重启

- 提供启动、查询、取消、取回四个操作。不设 ack，下载不续期。
- 产物和记录分别按服务端固定期限删除，具体数值在契约 issue 里确定。过期、收集失败、Pod 丢失分别表达。调用方离线超过期限即丢失产物，不重跑。
- **幂等。** 以「调用方 ID + Idempotency-Key + 规范化请求摘要」识别。内容冲突返回 409；记录保留期内的重复请求返回同一个 execution。
- **先登记、后创建。** 先在 DB 登记，再用稳定名称创建资源。创建回复丢失时按名称和 UID 核验已有对象。Pod 丢失记为 lost，不重建。CP 离线时由 `activeDeadlineSeconds` 停止 Pod，物理删除等 CP 恢复后再做。
- **容量。** 由 CP 准入（并发 execution 数、产物预留）和命名空间 ResourceQuota 共同限制。超限直接拒绝，不排队，不挤占 `agents` 中的 worker。

## 代价 / 残余风险

- **CP 完整失守**：攻击者能读 `agents` 中的全部 Secret（包括网关 Secret 和上游 key），能操作全部 worker 和执行命名空间。执行命名空间只隔离任务，不隔离 CP。
- **模型调用消耗**：任务可以在授权范围内任意消耗模型调用。请求数不是金额预算；共享上游的余额或限流仍可能影响 Codex。
- **共享进程命名空间**：任务能看到收集器的进程。阻止 signal、ptrace 和读取 `/proc/<pid>/root` 依赖 UID 隔离。
- **网关重启或滚动更新**会让在途 execution 失败。
- **产物不耐久**：节点或卷丢失后不恢复。

## 验证门槛

在 #234 内完成，证据写在评论里。

1. **收集结构**：在一次性命名空间中构造恶意任务，覆盖以下行为：符号链接、FIFO、超大文件、抢占收集器端口、SIGSTOP wrapper、fork 后台进程、读取收集密钥。这些都不能伪造清单或逃逸。还需验证：
   - OOM、Pi 期限、取消、`activeDeadlineSeconds` 四种情况下终止事实正确；
   - init 复制的运行时能在 benchmark formal 镜像上运行 Pi。
2. **授权**：依次验证登记、使用、超限、撤销、到期，以及网关重启后旧令牌被拒绝。CP 离线期间，在途执行能继续。
3. **链式 staged**：两次 execution 在不同 Pod 中，用 session 目录恢复同一会话。

任何一项失败都回到本 ADR 修订，不带着缺口进入实现。

## 何时重新评估

- 网关或 CP 需要多副本；
- benchmark 要求 treatment 对工具进程保密；
- 产物需要耐久性保证；
- 出现第二个调用方，且它需要不同的执行粒度。
