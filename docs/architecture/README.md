# 当前架构与所有权

本文描述 [ADR 0033](../adr/0033-domain-ownership-and-controlplane.md) 的源码落点，不是部署或 live 验收证明。运维步骤见[操作手册](../operations/ops-runbook.md)。

## 运行与信任边界

```text
浏览器 / 管理客户端 → CP HTTP adapter → 对应领域或 controlplane/usecase 跨域用例
                                      ├─ SQLite：单一数据库与迁移序列
                                      ├─ Kubernetes：动态 worker / execution 资源
                                      └─ gatewayclient → 网关管理面 :8081

常驻环境：一个 Pod / 一个主容器 / 共享资源预算及工作区
  公共基座 + 固定的 Codex/OMP 资产
  ├─ Worker bridge ← 私网 mTLS ← Paseo Central ← 原生客户端
  │  Central 持有 Host/会话；AP 准入并核验 Pod UID，Worker 运行原生进程。
  ├─ Worker Run host ← 私网 mTLS 4601 ← CP runworker
  │  CP 绑定定义和 Pod 并保存结果，Worker 监管 OMP SDK 进程并保存历史。
  ├─ TS ops-runtime ← CP 认证 TCP IPC :4600：受限文件/加载操作
  └─ 原生模型请求 → 网关常驻入口 :8080 → 对应协议出口

AP Sandbox：Caller → CP /v1/sandboxes → 独立执行命名空间 → daemon（mTLS、原 Pod UID）
  可选模型出口 → 网关执行入口 :8082
旧 Pi 临时执行：CP → inputs / task / collector → 产物交付
  task → 网关执行入口 :8082：逐请求临时授权
  inputs/collector ↔ CP：execution/protocol 签名协议（不是 worker IPC）
```

CP 是 Go 二进制与嵌入的静态控制台，本地和生产均不启动 Node/TS 子进程。配置 Kubernetes 时装配 worker TCP IPC；未配置时只提供本地 HTTP/DB，worker 操作不可用。各 Agent 共用环境不是安全隔离；独立资产镜像不意味着实例可以逐组件自动升级。

Paseo/原生客户端拥有原生 thread/turn/session。CP 对 AP 自定义 OMP Run 保存受理、绑定和结果，SDK 会话和历史留在 Worker。平台静态期望态由部署方的外部 GitOps / 静态 K8s 清单仓库管理，本仓交付程序、镜像、bootstrap 和参照，CP 只管理动态资源。

## 目录、规则与模型归属

| 目录 | 责任 | 不负责 |
| --- | --- | --- |
| `internal/controlplane/accounts` | 平台本地账号、密码校验、凭据撤销、多用户资源归属与实例公共资源库规则 | 资源编排、原生配置解释 |
| `internal/controlplane/environment` | 常驻生命周期、固定组合、算力、资源角色/UID/身份、wake/adopt/恢复、唯一资源 reconciler 与环境操作锁 | 模板、账号、Skill 导入、指令和原生配置解释 |
| `internal/controlplane/assembly/agentconfig` | Codex 来源/绑定及加载事实；OMP 模板、脱敏登记、实例快照与应用事实 | 生命周期、程序组合升级；两种原生格式不能统一为模型/角色 schema |
| `internal/controlplane/assembly/skills` | 内容/模板、导入选择、固定输入、分批覆盖与累计写入责任、首次派发及回执 | 隐式同步、跨批删除或从当前文件推断未知操作已完成 |
| `internal/controlplane/assembly/instructions` | 命名文本、原生目标预览、覆盖/清除与操作事实 | 项目指令、继承拼接、统一系统提示词 |
| `internal/controlplane/assembly/connections` | GitHub 稳定账号/OAuth、Lark 稳定 appId 命名配置、共享引用/删除政策及 Lark 受限原生操作的公开输入 | 原生用户 token/刷新真源、Secret 实际存取或通用授权框架 |
| `internal/controlplane/assembly/mcp` | 统一 stdio/HTTP 来源、Secret 敏感输入、精确接受快照/名字范围、显式应用、阶段结果及脱敏原生配置回读 | MCP 代理、自动安装、OAuth、手工采纳或会话真源 |
| `internal/controlplane/assembly/plugins` | 公共 Git/HTTPS/npm marketplace 清单发现与条目库、原生 Plugin 显式安装/启停/更新及 Hook 审阅信任编排 | 后台同步、第二份 Worker 插件期望态、独立 Hook 编辑器；安装成功或启用状态不替代 Hook 信任 |
| `internal/controlplane/usecase` | 创建时校验 Responses 生效上游、Codex profile、必选 GitHub 与可选 Lark，并原子固定首次输入；显式整组更新与必要配置准备；资源就绪后首次装配 | 已创建环境的 GitHub 补绑定、切换/断开，Lark 显式注入政策，全局 Manager、第二个 reconciler 或装配状态机 |
| `internal/controlplane/sandbox` | 临时工作区受理、排队、现场操作与回收；SQLite 保存键和清理事实，Kubernetes `SandboxAdapter` 实现 Runtime | Pi 的签名流程、任务编排或模型转发 |
| `internal/controlplane/execution` | 执行事实、终止/产物、资源契约；`environment` 管任务镜像准入，`service` 管运行交付，`protocol`/`pod` 保持签名与 Pod 程序边界 | 常驻 wake 或会话治理 |
| `internal/controlplane/agentrun` | 私有定义版本、来源请求幂等、一次性 Run 派发、证据与结果 | 原生交互、任务环境调度 |
| `internal/controlplane/native/{codex,omp,pi,paseo}` | 原生格式、参数、路径、发现、身份及加载语义 | HTTP、SQLite、client-go、完整环境登记对象 |
| `internal/controlplane/adapters` | `httpapi`、`sqlite`、`kubernetes`、`workerops`、`runworker`、`github`、`gatewayclient`、`registry` 的技术实现。OCI registry 只检查元数据，准入政策仍归 execution | 来源、账号、快照和内容选择政策 |
| `internal/controlplane/config` / `internal/controlplane/support/{apperr,audit,secretpolicy,workerimage}` | CP 启动配置 / 共享错误身份、审计事件、普通 JSON 敏感拦截与镜像引用校验 | 镜像服务、后台流程或用户装配引擎 |
| `internal/gateway` | 独立网关、配置快照、协议出口和临时请求授权 | Agent 配置、CP 执行阶段或第二份 CP 网关期望态 |
| `cmd/worker-bridge` / `internal/workerbridge` | Linux Worker 进程入口、原生 bridge 和独立 Run 监管。镜像和 supervisor 配置在 `workers/resident` | CP 不依赖服务端实现 |
| `internal/workercontract` | CP 与 Worker 共享的路由常量、`customruntime` 清单与 `mcpprojection` 脱敏投影结构，属于双方镜像的编译输入 | 不实现探测、处理请求或依赖三个服务实现 |

`agentconfig.Service/Profile/Snapshot/New` 是既有 OMP 专属 API；Codex 使用独立 `CodexService/NewCodexService`，不以同包为由混合原生模型。`internal/controlplane/support/` 下的 `apperr` 保留跨包 `errors.Is/As` 所需的 sentinel/RPC 错误身份，`audit` 只共享审计记录，`secretpolicy` 对普通 JSON 做大小、语法及可识别凭据拒绝检查，`workerimage` 保留共享镜像值语义与目标不可用错误；这些包不拥有业务用例或后台流程，也不形成共享业务模型中心。

```text
cmd/control-plane：构造真实依赖
  → HTTP adapter → 领域用例 / controlplane/usecase 跨域协调
领域 → 必要原生值与消费端窄端口
SQLite / Kubernetes / IPC / 外部 API adapter → 实现对应端口
cmd/llm-gateway → gateway；CP 仅经管理 HTTP 客户端访问网关
```

[AP Sandbox](../adr/0038-ephemeral-sandbox-domain.md) 是后续临时执行的唯一演进方向。迁移期间 `/v1/executions`、Pi wrapper、收集和交付仍完整运行。两域共享 SQLite 事务和 `gatewayclient` 的授权协议，不互相调用编排逻辑；内部 `/admin/executions` 不随旧公开 API 退场。

领域不导入 SQLite 等技术实现。SQLite 文件按能力实现存取，调用领域拥有的不变量；它不再定义跨域 DTO。HTTP 负责认证、解码、错误/响应映射及静态资源；导入选择、catalog 引用、装配预览/应用政策由所属能力处理。跨域端口使用明确输入，不把装配临时字段塞回 `environment.Container`。

`cmd/control-plane` 完整构造一份 `agentconfig.Application`，同时注入 HTTP 与 Creator。HTTP 直接调用其 catalog/OMP 激活用例；Creator 仅在创建、整组更新和恢复投影时复用它，不转发单领域激活，也不代为设置应用服务的 reloader 等依赖。Creator 的受理/读取端口只声明其实际消费的方法；SQLite 仍负责既有跨域原子事务，不因接口拆分而拆事务。

Skills、指令和 MCP 分别取得自己的最小准入事实；指令与 MCP 独立构造已安装 Agent 集合，不以另一个能力的 DTO 作为中间模型。JSON 可解析与存在完整组合是不同事实，不能混为一个准入条件。

`skills/inspect` 只核验实际布局、挂载、已安装 provider 与初始化回执；写入和恢复不扫描无关 Skill 内容。展示清单由独立 `skills/inventory` 读取，沿用相同准入校验；清单扫描错误明确返回失败，不伪造空列表，也不阻断无关目录写入或完成回执恢复。

## 受理、互斥与阶段证据

- 一个 CP SQLite、原迁移序列。已有环境只经 `RegisterEnvironment` 登记生命周期事实，保留原有输入校验，镜像引用检查与写入仍在同一事务内，不接受首次装配输入。首次创建经 `CreateContainerIdempotent` 将环境、固定组合、OMP 快照及首次内容/引用原子受理；不拆库或用异步事件代替事务。
- 一个环境操作锁表，创建受理沿用原有互斥；能力复用环境锁，不另建平行锁、队列或后台装配控制器。
- Secret 与 DB 不构成分布式事务。OMP 保留读取原值、准备精确 Secret、受理 CAS、失败恢复原值的顺序；已受理或不属于本次创建的资源不能被失败清理误删。
- 创建先固定组合和首次输入，再资源供给/观察/IPC 注册，最后由同一就绪回调协调首次内容操作。资源 running 不被装配失败改成资源失败。
- Skill/指令保留首次初始化身份、文件结果和必要责任范围，Reload 仅保存/返回汇总结果，不保留逐会话表或采用占位；超时与未知不是自动重放许可。
- 管理员导入成功发布的完整候选，三个镜像 tag 相同。创建与显式更新按实例的 Agent 选集提取子集；登记不滚动实例。更新受理在事务内复核登记候选与实例修订，已受理重放固定原目标。运行结果由 Kubernetes 独立观测并匹配 IPC PodUID。

```text
已保存 ≠ 已受理 ≠ 文件已交付 ≠ Reload 成功 ≠ 原生实际采用
资源 running ≠ 装配完成 ≠ 模型推理可用
```

## 恢复与删除矩阵

| 对象 | 普通恢复所用事实 | 禁止推断/副作用 |
| --- | --- | --- |
| 程序组合、卷、稳定身份 | 保存的完整组合、角色化引用、原 UID/资源 | 不取最新候选、不补空卷/身份冒充原数据 |
| Skills / 指令 | 已接受内容与责任；未知派发按持久回执核账 | 不读最新模板，不从当前目录倒推完成，不自动重发未知写入 |
| OMP | 原实例接受的文档、哈希及实例 Secret | 不从当前模板补造快照，不丢注释/未知字段 |
| MCP | 已接受实例 Secret、摘要和成功写者的精确平台名字范围；原生敏感文件只在内存卷重建 | 不读最新来源、不接管手工同名项、不恢复手工依赖/下载缓存、不从 Reload ACK 推断连接或工具采用；原登记丢失不从现场补造 |
| GitHub | 创建时固定的共享连接引用及该连接当前 OAuth 凭据；同账号重新授权只更新共享 Secret，无需重建 Pod | 不切换/断开已有关联，不为历史未关联环境补关联；不恢复旧凭据快照；purge 不删共享连接/Secret |
| Lark | 最后接受的应用选择及当前共享 Secret，从真源重建固定 worker 交付；原 worker-content 内各配置完整 config/data；默认 bot，user 由 CLI 自行刷新 | 不回退到创建时选择、不跨 worker 复制授权、不覆盖原生刷新结果；Secret 写入不证明投影或原生采用，缓存 token 调用成功不证明新 appSecret 已采用；移除不等于 logout/撤权，引用仍存在时由 DB 外键拒绝删除配置/Secret |
| AP Sandbox | 原 Pod/Secret 身份、操作键、网关登记和清理义务 | 物理清理后释放算力，撤权未决仍为 terminating；不补签、不在替身 Pod 重放 |
| 旧 Pi 执行 | 固定环境/runtime digest、执行/终止/产物事实 | 停止、收集、交付不可混为一个状态 |
| AP 自定义 Run | 已绑定 revision、内容 ID、Pod UID 和 Run ID，原实例持久观察 | 不向替代 Pod 重放，不从 SDK 历史猜测执行结果 |

release/wake、Pod 替换、恢复与显式再次应用/程序维护不同。配置失败或未知保留 Pod；不以重建掩盖错误或暗中升级。orphan adopt 不猜测无法证明的来源、快照或身份。purge 仅清环境所属资源及引用。

一体式 worker 的事实登记、维护转换和 adopt 接纳已退役；缺少固定组合的历史记录明确拒绝更新/恢复，保留原资源，不创建空卷或新身份。受支持拆分组合的 adopt 仍逐项核验原资源、身份与认证材料；带无法重建接受快照的装配事实须恢复原 DB。

## 运行资产、前端与契约

- `workers/resident`：公共基座、初始化、supervisor、gh/Git helper、固定 lark-cli 与组合冒烟；Lark 专用认证目录及敏感备份边界见 ADR 0025。
- `agents/{codex,omp}/resident`：专属程序、依赖锁与资产导出；`agents/pi/execution`：Pi 执行镜像/wrapper。保持原镜像上下文、真实 npm/进程边界，不按组合创建新矩阵。
- `agents/omp/resident/runner`：AP 自定义 OMP 会话入口，使用 `omp-assets` 锁定的 SDK。Worker 在创建时固定是否支持 Custom；Profile 可随时分配和移除，不安装资源。普通 OMP、Codex 和已有环境装配不从 Profile 继承资源。
  受管能力在 `internal/workercontract/customruntime/custom-runtime.json` 登记，控制面和 OMP 镜像读取同一文件。增加文本 Skill 时登记名称和指令；增加自定义工具时同时在 `runner/run.ts` 的 `registeredTools` 登记受信处理器并随 OMP 镜像交付。HTTP MCP 按服务 ID 和原始工具名登记策略，端点凭据保存在 Worker 的集群 Secret。Profile 保存所选条目，发布后由 Run 的 revision 和 contentId 绑定。
- `workers/ops-runtime`：公共受限执行端。测试清单由 `package.json` 唯一登记，文件级串行执行以避免多份 SDK 争抢启动资源；用例内的并发/断连验证不变。`ipc`、`paseo`、`agents`、`skills`、`instructions`、`mcp`、`plugins`、`lark` 保留实际分工；不决定来源选择，不增加任意 shell/路径入口。Lark 只执行固定原生命令，授权等待不长期占用公共 native writer，取消先等子进程关闭再回读；不传 token/device_code。MCP IPC 只传接受摘要、目标与 Reload 选择，敏感输入来自 Secret 投影；只读原生回读不证明连接。Plugin 生命周期沿固定原生能力，与 Hook 信任/开关分离；Codex 显式更新指定原生市场，OMP 更新指定插件，均不重写启用选择或授予内容信任。GitHub Secret 投影无需新增 IPC。
- `web/src/features/{environments,assembly,custom-agents,executions,gateway,runtime-assets}`：页面、请求与状态归所属功能。`custom-agents` 管理账号 Profile、运行环境条目及触发配置；文本和结果文件详情复用 `executions`。`api` 保留基础客户端和生成类型，`shared` 保留复用的展示、编辑和认证设施。
- 按通信双方定位契约与消费者：

| 通信双方 | 契约与消费者 |
| --- | --- |
| 运维控制台 / 管理客户端 ↔ CP | [CP HTTP](../../contracts/http/control-plane.yaml) 对应 `internal/controlplane/adapters/httpapi`。只有这份 HTTP 契约进入 [web 的 gen:api](../../web/package.json)，生成 `web/src/api/types.ts`。 |
| CP ↔ 网关管理面 | [Gateway HTTP](../../contracts/http/gateway.yaml) 对照 `internal/controlplane/adapters/gatewayclient` 与 `internal/gateway`。 |
| CP ↔ worker 内 TS 运维 runtime | [Worker ops IPC](../../contracts/ipc/worker-ops.schema.json) 对照 `internal/controlplane/adapters/workerops` 与 `workers/ops-runtime`。 |
| CP ↔ Sandbox | [独立 daemon 协议](../../contracts/sandbox/daemon/v1/protocol.md)；`cmd/sandbox-smoke` 从公开 HTTP 验收。 |
| CP ↔ Pi 临时执行 Pod | [签名协议与客户端](../../internal/controlplane/execution/protocol) 对照 `internal/controlplane/execution/pod` 的 inputs / collector。 |
| Paseo Central ↔ AP | [私有准入 HTTP](../../contracts/http/paseo-admission.yaml) 与 [Central ↔ AP 会话](../../contracts/agent-run/v1/paseo.md) 规定准入、观测与自定义会话语义。 |
| Paseo Central ↔ Worker bridge | [Worker bridge v2](../../contracts/worker-bridge/v2/protocol.md)、[工作区协议 v1](../../contracts/worker-bridge/workspace-read/v1/protocol.md) 与 [Codex terminal activity](../../contracts/http/worker-codex-terminal-activity.yaml)，对照 `internal/workerbridge`。 |
| CP ↔ Worker Run host | [Agent Run v1](../../contracts/agent-run/v1/protocol.md) 规定私网派发、回读与状态语义，对照 `internal/controlplane/adapters/runworker` 与 `internal/workerbridge`。 |

## 验证导航

验证入口见 [AGENTS.md](../../AGENTS.md#契约与验证)、[常驻镜像说明](../../workers/resident/README.md)及[运维手册](../operations/resident-and-paseo.md#常驻镜像-ci-与发布证明)。本地单测、认证 IPC、隔离模型/镜像夹具与实际集群/GitHub/LLM 验收分别取证。
