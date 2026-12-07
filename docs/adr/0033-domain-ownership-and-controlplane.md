# ADR 0033: 领域边界、装配所有权与薄控制面协调

- **状态**：Accepted

## 背景与约束

创建一个环境会同时涉及资源、固定程序组合、原生配置、Skills、指令和外部连接。若这些规则都归生命周期服务，新增装配能力会不断扩大该服务；若全部类型由 SQLite 层定义，领域政策又会随持久化实现组织。

目标是让事实所有者拥有模型和规则，而不是通过拆服务获得目录整齐。保留一个 Go module、一个 CP SQLite、真实 npm/镜像/进程边界，以及既有资源锁、事务、安全与恢复语义。原生客户端和 infra-gitops 的所有权不进入 CP。

## 替代方案与取舍

- **生命周期服务 + 全局 storage 模型中心**：短期接线少，但装配政策和业务模型仍由生命周期与持久化实现牵引。
- **只重命名目录**：不改变依赖和规则归属，无法阻止同类问题继续累积。
- **拆服务、拆库或通用 Apply/Manager**：增加外部一致性或统一模型成本，没有当前独立运行需求支撑。
- **模块化单体 + 薄跨域用例**：采用。保留同进程原子受理和锁，将技术与原生知识隔离到明确边界。

## 职责

保留一个 Go module、一个 CP SQLite 和实际 npm/镜像/进程边界；不因分包拆服务、拆库或建立第二套锁/恢复体系。

| 所有者 | 当前责任 |
|---|---|
| `accounts` | 平台本地账号、密码校验、凭据有效性及撤销、唯一管理员初始化和显式恢复；不汇总 GitHub/Lark 等外部身份 |
| `environment` | 常驻生命周期、固定组合、算力、角色资源引用、稳定身份与恢复；唯一资源 reconciler |
| `assembly/agentconfig` | Codex 来源、OMP 原生模板/实例快照及应用政策 |
| `assembly/skills` | 当前内容/模板、固定输入、覆盖和清理责任、回执 |
| `assembly/instructions` | 命名文本、覆盖/清除与应用事实 |
| `assembly/connections` | GitHub 稳定账号/OAuth 与 Lark 稳定 appId 命名配置、共享引用/删除政策；Lark 受限原生操作的公开输入与 Secret 保存事实，不拥有用户 token |
| `execution` | 临时任务环境准入、生命周期、Pod 签名协议与运行/收集/交付 |
| `agentrun` | 账号私有的 OMP 定义版本、一次性 C/R 受理、派发与汇报。SQLite 保存所用 revision 和目标 Pod，Worker 监管独立进程并保存 SDK 历史 |
| `gateway` | 独立三协议服务、管理写与逐请求执行授权 |
| `controlplane` | 创建输入的原子受理、显式整组更新、首次装配及账号启停与 worker 的薄协调；GitHub 创建必选且固定，Lark 创建可选、运行中可显式注入 |

规则归领域，controlplane 只组织用例；reconciler 调用同一入口，不另建装配控制器或通用 Apply/Manager。environment 消费准备后的配置，不解释模板、skills 或账号政策。

领域定义模型、不变量和所需窄端口；`adapters/sqlite` 实现持久化、既有迁移与跨域原子事务。环境、固定组合、首次输入、幂等和引用守卫在同一 DB 事务受理；保留环境/创建互斥的范围和顺序。Secret/DB 非分布式事务，只有未受理资源才允许失败清理，不能补偿删除已接受资源。

`native/{codex,omp,pi,paseo}` 只拥有原生格式、路径、参数、provider 和加载语义，不依赖 HTTP、SQLite、client-go 或完整环境对象。`adapters/{httpapi,sqlite,kubernetes,workerops,runworker,github,gatewayclient,registry}` 处理外部技术。Kubernetes 只解释资源与准备后的投影，OCI 组合准入规则仍归 execution。CP 通过管理 API 访问网关，不导入网关内核。

web 按 environment/assembly/execution/gateway/runtime-assets 组织实际业务，共享 UI/API 基础设施仅保留真实复用。契约源为 `contracts/http` 与 `contracts/ipc`；执行签名协议归 execution。`workers/resident` 拥有公共启动、工具和 supervisor，`agents/<agent>/<mode>` 只交付专属资产。

`internal/workerbridge/runhost` 执行并监管已接受的 Run。`agents/omp/resident/runner` 从固定只读 OMP 资产挂载启动 SDK。`agentrun` 的后台派发处理自己的 C/R 记录，与环境和装配 reconciler 独立。Run 合同与信任边界见 [ADR 0018](./0018-retire-cp-sessions.md#ap-自定义-omp-run)。

## 依赖与受理不变量

- 领域之间通过明确输入和消费端所需窄端口协作，不互相导入应用服务；进程入口构造实际依赖，不能把规则搬进 wiring。
- 创建与首次装配仍在同一 SQLite 事务中固定环境、组合、输入、幂等及引用；不能为了分包拆开事务，也不建立通用仓储框架。
- 环境操作锁和创建受理互斥继续覆盖原有竞争范围，资源就绪回调复用相同应用入口；不得另建装配 reconciler、锁表、队列或后台恢复循环。
- 原生模块接必要值而非完整环境/存储对象；Kubernetes adapter 只接准备后的内容和资源要求。OCI 元数据读取与任务组合准入不是同一个所有者。
- 保存、受理、文件到位、原生 Reload 与采用是独立事实。不能以一个通用成功布尔值抹平各能力的错误、清理责任和未知状态。

## 平台本地账号与认证

本地账号方案承接 [#386](https://github.com/lorelum/agent-platform/issues/386)。`accounts` 拥有账号模型、密码与撤销规则，服务内定义实际用例所需的窄持久化端口；SQLite 实现账号与稳定管理员绑定，HTTP 拥有 cookie、Origin、来源限速及进程内会话存储，cmd 装配同一账号能力并提供离线初始化/恢复入口。不建立统一身份框架，也不把独立 execution token 纳入平台账号。

密码采用 bcrypt，账号与管理员绑定按稳定 ID 保存；正常启动不按用户名同步、创建或重置管理员。随机 opaque cookie 仅保存摘要及账号凭据代次，每次请求由 accounts 读取当前启用状态、角色与代次。改密、重置、恢复及启停推进代次，使迟到登录结果不能在撤销后建立可用会话；改名不改变 ID 或撤销会话。保留内存会话的简单边界，接受 CP 重启需重新登录的代价，不增加持久会话或后台同步。

普通账号创建只接收用户名，创建及重置由 accounts 生成独立随机临时密码，仅在成功响应中发放，不存可读副本。持久化一个待改密标志，HTTP 在会话鉴权后限制其只能查会话、改密或注销；改密须使用不同的个人密码，清除标志并沿用既有代次撤销。相较共享固定初始密码，此方案避免用户推知其他账号初始凭据；不增加密码配置、发放队列、会话类型或后台流程，管理员离线初始化/恢复边界不变。

管理 Bearer 是绑定初始化管理员稳定 ID 的独立运维凭据，逐请求检查绑定账号状态和角色，不能兑换 cookie；密码操作不隐式轮换 Bearer。账号变更后独立追加现有审计，使用实际操作者 ID 和目标账号，不记录密码/哈希；审计失败不回滚已完成的账号操作。

资源归属接入 [#388](https://github.com/lorelum/agent-platform/issues/388)：worker 与配置/装配来源属于稳定平台用户 ID；查询先按 owner 过滤再分页，详情、日志、写入与原生操作同样授权，引用在受理事务校验同 owner。来源名称/身份在个人范围唯一；改名不迁移资源。未映射旧资源不可作为个人默认，不推断归管理员。

实例公共库由管理员发布和维护（[#402](https://github.com/lorelum/agent-platform/issues/402)）。私有装配引用继续按 owner 校验；公共显式选用在受理事务校验确切发布仍可用，包括对已使用版本重新绑定 MCP。原样保留或恢复已接受快照不回读公共库，避免下架或替换破坏已有环境。下架不撤回已公开定义的按 ID 读取，也不开放私人来源或凭据。

管理员个人上下文仍只使用个人配置；显式 `X-AP-Context: management` 维护全部 worker，候选按目标 worker owner 取值，审计保留实际操作者。管理 Bearer 自身是显式维护上下文。网关管理、运行时供给写和执行环境准入仍管理员专属；个人配置只读当前协议生效模型绑定与模型列表，不枚举任意上游。

禁用先提交账号禁用和会话撤销，再逐 worker 非阻塞尝试 release；持锁项报 busy，不阻塞其他项。受理 released 与实际 Scale(0) 分开报告。仅本次禁用将 running 原子迁为 released 时标记 `disabled_release`；失败/预先 released 不选入恢复，重复禁用不清空已选项。重新启用只提交这些 released 项的 wake，普通恢复到 running 后清标记；改密/重置不改变选择，部分失败保留给显式处置，不设批次/队列/新后台循环。初始化及联合迁移验收归[运维手册](../operations/ops-runbook.md#多用户资源迁移与独立直连密码388)；代码/fake 通过不代表旧共享原生凭据已切换。


## GitHub 连接与授权

### 授权方案取舍

手工 PAT 便于细粒度限定仓库，但需要人工录入和轮换；它不是当前网页登录方案的兼容回退。让每个 worker 自行登录会把账号状态、交互进程和凭据持久化分散到实例，无法满足命名共享连接的所有权。

CP 复用原生 GitHub CLI OAuth App，避免自建 App/刷新器；代价是接受广泛 `repo` scopes、组织/SSO 限制及一个受控的登录进程边界。按尝试隔离临时目录和保存状态是防串登录、取消迟到与未知提交所需，不扩展为通用授权工作流。

### 授权边界

采用 CP 内固定 gh 2.97.0 的原生 device flow，使用 GitHub CLI OAuth App，不自建 App、不手工录入 PAT。基础 scopes 为 `repo, read:org, gist`，属于广泛 OAuth repo 权限，不是细粒度限定仓库授权；组织/SSO 仍可能限制仓库访问。token 长期有效但可被撤销，没有 refresh token、固定到期轮换或后台刷新。

- CP 与公共 worker 基座固定交付 gh，无运行时下载。CP 登录使用非交互 `--web --hostname github.com --git-protocol https --skip-ssh-key --insecure-storage`，不额外请求 scopes、不上传 SSH key、不配置 Git helper；worker 不执行登录，只消费已选择的共享 Secret。
- 每次尝试独立私有 tmpfs 目录，HOME/GH/XDG/TMP 指向该目录，不继承宿主 token、登录、keyring、代理/debug 或浏览器环境。启动验证实际登录目录为可写 tmpfs 及 gh 版本，失败不降级磁盘；结束等待子进程并删除目录后才进入保存，清理失败不成功。关闭取消待授权进程，重启不恢复尝试并清理残留。
- 浏览器只接收固定 GitHub verification URI、用户验证码和筛选的公开进度，不接触 device_code/token 或原始进程输出。服务端读取 token 后以 `/user` 核对稳定数字 account ID 和实际 OAuth scopes；同账号更名可更新 login，其他数字账号拒绝。账号/scopes 检查不证明具体仓库可用。
- 尝试仅保留在当前进程内存，授权等待最多 15 分钟；同配置互斥、同 ID/输入只回读不重放。取消/到期在 Secret 保存边界前再次检查，迟到结果不得写入；保存派发后取消仅回读，不宣称旧凭据未变。写结果无法确定保留 unconfirmed，不自动重写或补偿删除；本进程阻止同配置再次授权/删除，由维护者核对后显式处理。CP 重启后 404 不能证明未写入。
- 凭据唯一持久真源为 `<config-id>-oauth` Secret 的 `token`，无 worker owner；DB 仅公开元数据、选择和引用。保存携带 resourceVersion，专用 OAuth 写禁止隐式 Retry-After 重放与重定向，避免未知提交被后续冲突掩盖。
- 每个平台用户只有一份 GitHub 配置；创建 worker 必选本人的配置且创建后固定，不提供切换/断开入口。重新授权只更新同一数字 GitHub 身份的同一 Secret，不重建 Pod、程序或会话。删除引用守卫、purge、release/wake 与角色数据/身份沿用既有生命周期；投影最终一致，平台删除不等于 GitHub 撤销。
- 迁移保持连接 ID、数字账号、login 和 worker 引用，只允许 OAuth Secret 供给；平台专属旧 PAT Secret 启动清理失败即拒启，未重新授权者失败关闭，不把旧凭据复制或重标为 OAuth。原始 SQL 不改写；Down 只恢复引用名，不恢复凭据或撤销 OAuth，不能承诺授权无损回退。

当前实现真源为 `internal/assembly/connections/`、`internal/adapters/github/`、`internal/adapters/kubernetes/github_secrets.go` 和 HTTP 契约。操作见 [运维手册](../operations/ops-runbook.md#github-网页授权与-worker-供给)。真实 tmpfs、GitHub OAuth、组织与仓库可用性需要各自现场证据，fixture 不替代验收。

## Lark 应用与原生用户授权（#377）

- `assembly/connections` 拥有 Lark 稳定 appId/平台、命名、共享引用/删除、Secret 保存及显式注入；`controlplane.Creator` 解析可选初始应用，`adapters/sqlite` 在创建事务校验组合能力并写入外键关联。配置的应用身份不可变；worker 可在生命周期锁内接受新的选择或移除，平台登录等待时拒绝切换。创建幂等身份包含初始 Lark 配置 ID，重放不改绑。
- `adapters/kubernetes/lark_secrets.go` 保存共享应用 Secret，并按当前接受选择派生固定 `<worker-id>-lark` Secret；Pod 整目录只读挂载，不通过应用环境变量或卷引用切换选择。共享轮换逐 worker 报告交付结果；恢复按最后接受选择重交付，不回退。DB 外键拒绝删除仍有引用的配置；单 worker 清理仅删除其派生 Secret。
- `workers/resident/lark-cli` 为每次调用固定同一投影代际及密钥 FD，原生配置只引用 `/proc/self/fd/3`；各配置独立保留本 worker 的原生认证目录。`workers/ops-runtime/src/lark` 拥有受限原生用户状态、显式 scopes 授权、定向本地退出、进程等待/取消与回读。`lark/status` 同时提供投影支持和登录忙碌状态，不另设切换检查 RPC。投影交付、原生采用与业务权限分开，不做业务 API 探测、版本重复探测或 shell/路径/RPC 透传。等待登录不保留公共 native writer；同一 Lark 登录结束前拒绝重叠登录/退出。
- token、刷新、DPoP 和写回由 CLI 拥有，CP/HTTP/IPC 不传递 token/device_code，不写第二份认证真源或建立刷新后台。完整专用目录及敏感备份/恢复的窄例外见 [ADR 0025](./0025-resident-data-and-assets.md#lark-原生认证的窄凭据例外377)，不扩大到应用 appSecret、模型 key 或其他 CLI/MCP。
- 外部 CLI 页面维护应用配置与共享 Secret；配置条目分别提供「注入」与「用户授权」。注入选择运行中 worker，提供注入/更换/移除并分别显示已接受选择、交付和原生采用；授权仅选择引用该配置的 worker，无引用时禁用，原生授权和本地退出保留在授权弹窗。环境概览只展示应用和用户摘要，不另设 Lark 卡片或写入口。权限不完整可能已经写盘，取消/未知不等于未写；本地退出不宣称服务端授权全部撤销。真实登录/刷新/Pod 恢复等现场验收与局部测试分开。

## 理由与边界

按变化原因和事实所有者划分，保留单进程事务和明确互斥，避免以通用配置对象抹平来源与效果。共享连接与稳定账号复用现有 Secret 投影/资源恢复；独立内存登录和保存边界保护避免串登录、凭据落普通盘及取消/未知误报。

普通恢复不读取最新 Skills/指令模板，OMP 使用已接受实例快照，GitHub 使用原共享连接的当前 OAuth Secret。保存、受理、文件到位、Reload 和采用分别表达，失败/未知保留 Pod，不隐式升级或重放。当前架构归 `docs/architecture`，操作归 `docs/operations`，验收记录仅证明已观察结果。

## 后果与重新评估条件

窄端口不能消除跨域事务和效果顺序，目录分层也不能代替恢复验证。装配、资源与原生效果仍在同一用户操作中发生，维护者需要保留事务受理、资源身份、回执和实际运行证据，而非只以编译通过判断边界成立。

真实跨域用例无法保持现有一致性、原生契约出现新的持久化需求，或出现独立运行/安全隔离要求时重新评估。新增一种装配能力或 agent 本身不构成拆服务、统一配置引擎或动态注册的理由。
