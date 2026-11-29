# AgentPlatform 常驻 Agent 运行架构提案

**业务实例直接运行所选 Agent 的服务镜像，一个实例可以处理多个 session。开发者工作区则把所选 Agent 放进同一个 Pod，共享代码和工具，按需使用 Paseo。** 两者复用 AP 的插件登记、资源编排和恢复能力，各自承担实际需要的进程和磁盘成本。

第一个值得做的原型是**一个没有 Paseo 的 Pi 业务实例**。让两个真实 session 同时工作，结束后释放内存，换 Pod 后分别接着对话。再用一款 AP 源码从未提到的 Agent 检验插件入口。共享 Paseo 网关能省多少，单独在需要完整开发体验的工作区里验证。

本文是设计提案。分析基线为 AP `6896022` 与 AP 锁定的 Paseo `v0.17.4`。插件 manifest、业务接口和目标拓扑为拟议合同。daemon 源码分析、历史实现及进程测量见 [Paseo 开发工作区专项](./paseo-execution-design.md)。

## 1. 一种 Agent、一个实例、一段会话

**Agent 型号**指一种程序或发行版，例如 Codex、Claude Code、团队基于 Pi 改出来的售后 Agent。一个型号可以支持多个 LLM，模型和工具由产品配置决定。**插件**交付一个型号的版本化制品和运行说明。**实例**是 AP 为某个使用方部署的运行环境，有自己的地址、凭据和数据。**session** 是一段可继续的对话，**turn** 是其中一次输入和随后的执行。

例如，售后产品有一千段历史对话，眼下两段正在生成。同一信任域内的这些会话可以交给一个售后 Agent 实例。Pi 服务只需为两段活动对话打开对象，其余历史留在磁盘。开发者在一个仓库里让 Codex 改代码、让 OMP 同时分析测试，则是一个工作区里有两种原生运行时。容量规划要分别数历史会话、活动会话、进程和 Pod。

**AP 自定义 Agent 已经有了业务定义这一层。** 在 `ap-omp` 中，维护者通过 `agent.yml` 给一个 Agent 设置 ID、revision、模型、指令，选择 Skill、工具和 MCP。每次从 Paseo 工作区选择该版本，插件就用这份定义打开一个 OMP SDK session。历史绑定定义版本和内容指纹。一个 OMP runtime 因此可以交付许多用途不同的 Agent，同一份定义也能反复开出独立会话。[定义样例](../../agents/omp/custom-agent/examples/agent.yml) · [版本与指纹](../../agents/omp/custom-agent/server/definitions.ts) · [会话装配](../../agents/omp/custom-agent/runtime/agent.ts)

设计中应把 **runtime 插件版本**和**业务 Agent 定义版本**分别固定。比如“售后助手”和“报告助手”只在指令、工具和模型上有差异时，可以复用同一 OMP 镜像；需要不同权限或数据边界时，仍然创建不同实例。对于支持定义的 runtime，实例固定镜像 digest，同时固定插件可读取的定义制品及其资产摘要。定义文件、格式校验与装配由插件负责，CP 将接受的制品交付给实例。独立业务服务可以复用已有定义读取和原生装配逻辑，配上服务入口；开发工作区继续通过 Paseo 选择定义。碰到新引擎或无法用现有定义表达的执行行为，才需要编写或发布相应的 runtime 代码。[Paseo 选择入口](../../agents/omp/custom-agent/client/workspace-menu.tsx) · [按 session 管理 runner](../../agents/omp/custom-agent/server/provider.ts) · [资产装配](../../agents/omp/custom-agent/server/assembly-config.ts)

~~~mermaid
flowchart LR
    admin[管理员或产品部署方] --> cp[AP 控制面]
    cp -->|固定版本、资源、卷| k[Kubernetes]
    k -.创建和恢复.-> biz
    k -.创建和恢复.-> dev
    app[业务后端] --> svc[实例 Service]
    svc --> biz["业务 Pod · 售后 Agent 服务"]
    biz --> history["实例卷 · 多段会话历史"]
    user[Paseo 客户端] --> host[工作区 Host]
    host --> dev["开发 Pod · Paseo、Codex、OMP 和共享代码"]
    biz --> llm[LLM Gateway]
    dev --> llm
~~~

## 2. 从 daemon 看哪些职责需要留在 Pod

在 AP `6896022`，Go 的 Host 代理按工作区名选 Service。Pod 里的 `supervisord` 拉起官方 Paseo supervisor 和 AP 运维 Node 进程。前者再启动 daemon worker，后者监听 `:4600`，处理 CP 的受限运维请求。早期 `central-v1` 确实给每个 Pod 留了一套完整 daemon；后来的 `remote-v1` 带有独立执行入口，中央执行连接关闭会关闭执行 runtime。两版均已撤回。[Host 代理](../../internal/adapters/httpapi/paseo_vhost.go) · [supervisord 配置](../../workers/resident/supervisord.conf) · [历史版本源码对照](./paseo-execution-design.md#当下的运行方式)

| daemon 承担什么 | 用户发一句话时发生什么 | 在目标结构中归谁 |
| --- | --- | --- |
| 客户端连接与交付 | WebSocket 的 `hello` 完成认证；`Session` 检查权限、接收消息和订阅，把增量交给桌面或手机 | 使用 Paseo 的工作区沿用 Paseo。业务产品消费插件的业务或原生协议 |
| 会话生命周期和历史映射 | `AgentManager` 选 provider、创建或恢复对象、处理排队及审批。`AgentStorage` 等保存 Paseo 记录和原生会话引用 | 开发入口管自己的客户端状态。业务插件持有原生会话和必要回执。CP 的管理粒度到实例为止 |
| 与 Agent 通信 | Codex adapter 用 JSON-RPC 调本地 `app-server` 的 `thread/start`、`turn/start` 等；标准 OMP 以 stdio 换行 JSON 驱动 `rpc-ui`；AP 自有 `ap-omp` 另有插件与 SDK runner | 通信适配与 Agent 一起发版。能嵌 SDK 或提供原生网络服务的型号可省一层进程；仅有 stdio 的型号由插件持有子进程 |
| 开发环境服务 | daemon 还装配文件、Git、工作区、终端、插件、调度、语音和 Hub。终端、插件和后台工作各有生命周期 | 开发工作区按功能提供。业务镜像只带业务工具所需的程序、文件与凭据 |

官方代码可从 [bootstrap](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/bootstrap.ts)、[客户端 Session](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/session.ts)、[AgentSession 接口](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/agent-sdk-types.ts)、[Codex adapter](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/codex-app-server-agent.ts) 和 [OMP CLI runtime](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/omp/cli-runtime.ts) 读到进程边界。AP 自有 OMP 的源码见 [provider.ts](../../agents/omp/custom-agent/server/provider.ts)。

## 3. 两种 Pod 具体跑什么

| 决定 | 业务常驻实例 | 开发者工作区 |
| --- | --- | --- |
| 部署单元 | 一个型号的服务镜像直接作为主容器。默认单副本，实例可配置活动会话上限 | 一个开发主容器，装入所选型号的程序资产。成员在同一 checkout 工作 |
| 会话和进程 | Pi 类 SDK 可在一个服务进程中运行多个会话。原生 server 可以直接复用。CLI 插件按实际能力管理子进程 | Paseo 或原生客户端选择型号。各型号按需启动；审批、长期终端、后台任务决定何时可回收 |
| 附加服务 | 无需统一 worker、Paseo、开发终端、插件宿主和 AP 运维 Node。需要 stdio 转接的型号把它放进自己的服务入口 | 原有 Paseo 工作区保留 daemon、身份、历史和承诺的运维操作。新工作区按选定的交互入口、能力和组合装配 |
| 磁盘 | 可执行文件随镜像运行，按产品选持久数据卷和工作目录。可重建缓存与业务历史分别控制保留量 | 共享一份 workspace，各型号有自己的原生状态目录，启用 Paseo 才需要其身份和元数据。程序资产只读交付 |
| 隔离与扩容 | 一个实例属于一个产品及明确的工具、数据和凭据信任域。增加并发先利用单实例容量，再为新会话增加独立实例 | 同一工作区里的 Agent 能影响同一批文件。不同信任域的任务和凭据使用独立工作区 |

**可以取消通用 worker。** 插件提供网络服务时，Kubernetes Service 就是实例的稳定入口。Pi 插件把 HTTP 和 Pi SDK 放进同一进程；原生 server 的协议能被调用方直接消费时，它本身就能当主进程。对仅有 stdin/stdout 的 CLI，始终需要有代码拥有管道、stderr、取消和子进程回收，这段代码随型号交付。模型请求可经独立 LLM Gateway 发出。业务调用不绕经 CP 或 Paseo。[Kubernetes Service](https://kubernetes.io/docs/concepts/services-networking/service/) · [Pi SDK](https://github.com/earendil-works/pi/blob/v1.5.0/packages/coding-agent/docs/sdk.md) · [网关职责](../adr/0022-client-neutral-gateway.md)

共享服务也能用 Kubernetes `exec` 启动 CLI 并保持双向流，`attach` 连接指定容器主进程，`port-forward` 转发已有端口。这些功能没有提供“重新连接 session A 正在等审批的 turn B”的标识、历史和回执。把长会话的 stdio 移到中央，还要承担每条流的缓冲、重连和 API server 流量。能容忍中断的短程序可以只用 `exec`；长连接业务用 Service 已能省掉通用 worker。共享 Paseo 则是为保留其文件、终端、订阅和配对体验而评估的开发者方案。两者取舍看恢复语义及总资源消耗，毫秒级差异只记录。[Kubernetes Pod 子资源](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/) · [原生端点与传输探针](./paseo-execution-design.md#能否取消-pod-内的专用执行端)

## 4. 一款新 Agent 怎样成为插件

插件作者在自己的仓库锁依赖、构建 OCI 制品、跑合同测试并发布。AP 接受一份版本化 manifest。**型号 ID 开放，交付形式与运行合同版本有限且可验证。** 一个发行版可以只交付业务服务、只交付工作区资产，或交付两者。版本号供人选择，部署、恢复和回退使用接受时的 digest。

下面是基于 Pi 的售后 Agent，只交付业务版。制品引用为占位符。凭据、卷容量和并发上限在实例创建时绑定。

~~~yaml
apiVersion: ap.lorelum.io/agent-plugin/v1
id: support-pi
version: 1.0.0
service:
  image: <repository>@sha256:<digest>
  platform: linux/amd64
  endpoint: { profile: resident-session/v1, port: 8080 }
  readiness: { httpPath: /readyz }
  concurrency: in-process-multiple
  capabilities: [resume-history, cancel-turn]
  storage:
    - { role: state, mount: /data, writes: support-pi/1, reads: [support-pi/1] }
~~~

- **服务交付**以镜像的 `ENTRYPOINT` 启动。可选择业务会话合同或其他版本化的原生协议，调用方必须支持所选协议。分别声明执行方式（同进程、多子进程、单活动会话）、历史恢复和取消等能力。并发由插件实际限制，单会话实现不能靠增大实例配置假装支持并行。
- **工作区交付**描述资产 digest、架构、所需 libc/解释器 ABI、只读资产根、相对可执行入口、状态挂载及可选的客户端适配。一个实现 ACP 的工具可声明程序和参数，让 Paseo 的通用 ACP provider 通过 `extends: acp` 和 `command` 接入。组合快照保存 provider ID、挂载后的绝对 argv 与原生状态目录；工作区装配时投影到 Paseo 的 `agents.providers`，保护已有用户配置，遇到同名冲突在准入时报错。验收要在原客户端选择该型号、发一轮并恢复原历史。专有协议沿用兼容的上游 provider，或由插件另交付适配；审批、文件和恢复分别验证。[Paseo 通用 ACP 注册](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/provider-registry.ts#L832-L878)
- **实例装配**只允许规定的资源角色、程序/状态挂载、配置文件及 Secret 投影。路径互不覆盖；插件不能引入任意 Pod YAML 或宿主目录，也不能指定别的实例的 Secret。产品 owner 从授权绑定中选择，CP 创建时检查。专用参数用插件随附的配置 schema 校验，由插件解释为原生格式。首版控制台可按通用字段收集输入并显示验证结果。
- **准入单位是完整可运行组合**。业务实例的最小组合是一份服务镜像与合同；工作区还包括基座、交互入口、所选资产、适配版本和挂载布局。对确实要用的组合做真实启动和协议冒烟，登记准确 digest 集合。各插件独立发版，无须预构建所有排列，也不能由两个单项测试推断混装兼容。[ADR 0029](../adr/0029-multi-agent-resident-environment.md)
- **发布所有权**。AP CI 验证通用 renderer、合同夹具和 AP 自己维护的组合。第三方仓库负责其制品和原生兼容性，管理员登记制品来源与目标环境验收结果。AP 既有的 Plugins 功能管理装进 Codex/OMP 的原生扩展，独立于这里登记完整 Agent 的目录。[现有原生扩展](../../internal/assembly/plugins/service.go) · [已有发布矩阵](../../.github/workflows/ci.yml)

## 5. 一个产品怎样调用两个 session

产品后端用获授权的应用身份取得实例。AP 返回实例 ID、集群内的稳定服务地址及合同版本。产品在每条业务会话记录保存 `(instanceId, sessionId)`，后续按这对值定向。初版一个实例绑定一个受信应用，由产品校验终端用户对该会话的权限；插件经 TLS 接入并校验实例专用应用凭据（复用受信内部入口终止 TLS 时，限制后端来源），绑定会话的所属应用。调用 Secret 通过授权的 Secret 引用交付，日志和实例查询不返回原值。只知道地址、实例或会话 ID 的其他调用方不能访问。常驻模型入口 `:8080` 依赖网络准入，临时执行 `:8082` 有自己的令牌，两者均不能为业务入口证明 caller 身份。[网关协议与授权](../adr/0021-gateway-protocol-groups-execution-auth.md)

`resident-session/v1` 是希望互换 Agent 型号的产品可选择的 HTTP 合同，由插件服务直接提供。需要完整原生功能的产品也可以消费插件声明的原生协议。

| 调用 | 对业务可观察的结果 |
| --- | --- |
| `PUT /sessions/{s}` | 首次创建返回实例内的会话引用。同一身份、键与参数重试返回原引用，参数冲突返回 409 |
| `PUT /sessions/{s}/turns/{t}`，请求含 `input` | 先校验并持久受理，再返回 202 和回执地址。重复提交同键同内容取回既有状态。同键异内容、同 session 有其他活动 turn 返回 409；实例达到并发上限返回 429，未受理，可稍后重试 |
| `GET /sessions/{s}/turns/{t}`，或订阅该资源的 `/events` | 查询返回受理、运行、终态或结果未知及可回读结果。连接断开只解除订阅；慢消费者超出有界窗口时重新读取快照，终态保留可回读位置 |
| `POST /sessions/{s}/turns/{t}/cancel` | 插件声明支持时转给原生 turn，只有原生确认才报告已取消。需要人工审批的产品选有相应合同的原生入口，或在有真实调用方时定义审批扩展 |

同一 Pod 可以同时处理工单 A 和 B。插件分别打开两者的原生 session，各自持有工具状态、会话目录、订阅和取消句柄；取消 A 不影响 B。Pi 的 `createAgentSession()` 为一段对话构造一个对象，`SessionManager` 持有可恢复的原生历史。完成且无待处理工作时解除订阅、释放对象，再次请求时从该历史打开。工具若修改进程 cwd、全局环境或共享账号配置，必须传入会话级配置，或使用独立进程/实例。这里的多会话、崩溃恢复和自研扩展仍需在同一个 Linux 实例内验证。[Pi v1.5.0 SDK](https://github.com/earendil-works/pi/blob/v1.5.0/packages/coding-agent/docs/sdk.md) · [AP 的 Pi 锁版](../../agents/pi/execution/package-lock.json)

**断线与崩溃分开处理。** 插件在首次可能产生副作用前，按 `(sessionId, turnId)` 持久保存受理事实和请求摘要，绑定原生引用；现有原生记录能提供等价事实时直接复用。把同一 session 的活动占位和受理写入同一原子操作，防止两个并发请求同时通过。终态保存可回读的结果引用。同一键在会话保留期内保持幂等。换 Pod 后检查原生历史，能证明成功或中断的据实返回；无法判断工具是否已经执行的返回 `unknown`，禁止自动再调用一次。成功回执同时固定最后确认的原生历史位置。若原生已追加部分记录而终态回执未落盘，先对账；能证实可续位置时，产品可从该位置显式发起新 turn，保留前一轮副作用未知的事实。无法确认位置时返回需恢复，阻止继续写入这段历史。保留历史、恢复正在运行的任务、恢复待审批交互是三项独立能力；挂起的审批或后台工作也不能仅因客户端断线被清理。

## 6. 控制面一次性改哪里

现有 `POST /v1/containers` 进入 `controlplane.Creator`，在 SQLite 里原子固定环境、组合和初始装配；`environment.Service` 供给 Kubernetes 资源，等 Ready 并注册 IPC 后标记 running。组合虽然用 map 存，`IsResidentAgent` 只认 Codex/OMP，HTTP 登记还要求固定的三个仓库且同 tag。模板、TS 运维、Web 表单和发布矩阵各自写死型号。开发环境的 GitHub/配置准入也不适用于所有业务。[创建用例](../../internal/controlplane/create.go) · [候选登记](../../internal/adapters/httpapi/resident_combinations.go) · [型号校验](../../internal/environment/resources.go) · [Pod 观测](../../internal/environment/resident_observation.go) · [运维注册](../../workers/ops-runtime/src/index.ts) · [创建表单](../../web/src/features/environments/CreateEnvironment.tsx)

保留同一 CP、SQLite 和环境 reconciler。下面的类型和 API 路径为拟议落点。

| 代码归属 | 改动与规则归属 |
| --- | --- |
| `contracts/http/control-plane.yaml`、`internal/adapters/httpapi` | 管理员登记插件、接受已验证组合，用户读获授权目录。已有创建入口新增带模式的 service/workspace 请求；旧请求保持原语义。Web 从目录读可用型号、组合和能力 |
| `internal/environment/plugin.go`、`internal/adapters/registry` | environment 校验 manifest、模式、数据格式与组合。OCI adapter 复用已有元数据和 digest 解析，共有 OCI 值归已有 `internal/image`。登记时核对来源、目标平台和 digest，CP 只处理声明数据。[OCI 实现](../../internal/adapters/registry/registry.go) |
| `internal/controlplane`、`internal/adapters/sqlite` | Creator 按模式执行准入。复用现有受理事务、owner、幂等键与修订号。插件版本和接受组合各自不可变；实例保存含全部制品、配置摘要/Secret 引用、角色化卷和协议版本的固定目标。之后修改目录不触发更新。[已有组合存取](../../internal/adapters/sqlite/resident_combinations.go) |
| `internal/environment`、`internal/adapters/kubernetes` | 根据目标渲染业务主容器与 probe，或开发基座与资产。Service 仅暴露声明的入口。业务 running 要求目标镜像、Pod UID、原卷与归属核实，且插件 probe Ready。开发旧路径还要求认证 IPC 注册。无运维能力的业务实例不生成 IPC Secret 或虚构回执。[模板](../../internal/adapters/kubernetes/templates/deployment.yaml) · [生命周期](../../internal/environment/lifecycle.go) |
| 插件作者的仓库和可选的交互入口 | 插件实现 SDK/CLI 适配、并发和数据兼容。业务协议库可复用，无语言限制。新型号只需配置时直接投影文件；确需原生热加载时另外声明其运维能力，独立验证。旧运维 IPC 保留限定方法、严版本和授权边界。[运维契约](../../contracts/ipc/worker-ops.schema.json) |

例如，管理员用 `PUT /v1/agent-plugins/support-pi/versions/1.0.0` 登记清单，用 `POST /v1/resident-targets` 接受通过冒烟的服务组合。产品向 `POST /v1/containers` 提交 `{"kind":"service","name":"support","targetId":"support-pi-1","maxActiveSessions":2}`。服务端从登录身份取得 owner，从实例的已授权绑定取得运行配置，响应给出实例 ID 与资源状态。资源就绪后，产品在实例地址按上节创建 A 和 B。

在代码中，`cmd/control-plane` 把 registry 客户端和 SQLite store 注入登记用例。登记做 `AcceptPlugin(ctx, manifest, inspector) → PluginRelease | error`，只在此时查询 OCI；创建在受理事务内做 `ResolveTarget(accepted, selection) → ServiceTarget | WorkspaceTarget | error` 并保存结果。reconciler 按已保存类型调用 `RenderService(instance, target)` 或 `RenderWorkspace(instance, target)`，向 K8s 提交资源并观察就绪。wake 也从该实例快照恢复。更换售后 Agent 的 Pi 版本只涉及插件、登记及相应组合验收；若要向多种产品提供此前没有的通用审批语义，才需修改业务协议及实现它的插件。

## 7. 内存和磁盘怎样决定取舍

**已有内存基线。** 2026-11-29 的三个生产 `baseline-v2.51` Pod 样本中，Paseo 主进程约 166–176 MiB PSS，官方 Node supervisor 约 24–25 MiB，两者合计约 **190–201 MiB/Pod**。另有终端约 28–33 MiB、插件约 78–80 MiB、AP 运维 Node 约 62–64 MiB、外层 supervisord 约 21 MiB。一个样本另有三个 OMP/Bun 进程，合计约 **793 MiB PSS**。样本的历史、连接和在途负载不同。这组数据提示了两项独立机会：减少每实例固定服务，以及降低原生会话并发的增量；新拓扑的净节省要等同负载对照。[现场观测及口径](./paseo-execution-design.md#2026-11-29-现场观测)

**已有磁盘基线。** 开发模板的 workspace 请求 20 Gi，Paseo home 1 Gi，选 Codex 增加 1 Gi，选 OMP 增加 5 Gi。Codex、OMP、两者同装分别请求 **22、26、27 Gi**；启用 worker-content 再加 1 Gi。Codex init 把程序复制到每个 Pod 的磁盘 `emptyDir`，多一份实例级程序副本；OMP 使用只读 OCI image volume。业务直接使用镜像 rootfs 可省去显式复制和通用开发依赖。开发侧的只读资产须在目标 runtime 验证执行权限、解释器、动态链接和 ABI；需要复制时把复制量单列。release 到零副本仍保留实例数据卷。[卷定义](../../internal/adapters/kubernetes/renderer.go) · [Pod 挂载](../../internal/adapters/kubernetes/templates/deployment.yaml) · [Codex 资产导出](../../agents/codex/resident/export-agent-assets) · [Kubernetes 临时存储](https://kubernetes.io/docs/concepts/storage/ephemeral-storage/)

**节点实测。** 2026-11-29 在同一 RKE2 节点读取三个运行中的 `baseline-v2.51` 工作区。前两个装 Codex + OMP，第三个只装 OMP。下表是容器内按挂载目录执行 `du -sx -B1` 后换算的已分配 MiB，四舍五入。只读挂载展示程序树的大小，不能把三个视图相加当成三份物理存储。

| 挂载或目录 | 工作区 1 | 工作区 2 | 工作区 3 | 为什么影响设计 |
| --- | ---: | ---: | ---: | --- |
| 每 Pod 的 Codex 程序副本 | 403.3 | 403.3 | — | 两个独立 emptyDir 合计约 807 MiB，随有 Codex 的 Pod 数增加 |
| 只读 OMP 程序树 | 1,113.6 | 1,113.6 | 1,113.6 | 同节点、同镜像，三个挂载展示同一版本的内容 |
| 各自的 Paseo home | 1,025.3 | 1,021.6 | 1,025.7 | 三个独立卷各自落盘 |
| 其中的 `models/` | 984.3 | 984.3 | 984.4 | 属于上一行；三份合计约 2.88 GiB。单凭目录容量不能证明文件完全相同，也不能推断已加载进内存 |
| 实际 workspace | <0.1 | 151.3 | 17.5 | 同样申请 20 Gi 的工作区，真实用量差异很大 |

读取该节点 containerd 收录的 linux/amd64 镜像 manifest，以压缩层 descriptor 的字节数计，resident 基座约 **950.3 MiB**，Codex 资产约 **399.1 MiB**，OMP 资产约 **573.3 MiB**。三者按 layer digest 去重共 36 层，约 **1,765.4 MiB**。这个值描述制品层，与节点展开后的 snapshot、每 Pod 的程序副本、PVC 实占分别核算。

这给出两项可优先验证的磁盘优化。业务版从干净镜像出发，只装所选运行时和必要工具，省去整套 Paseo home。开发版即使保留原 daemon，也可先验证 Codex 的可执行只读交付；对确实使用相同 digest、无需在原位更新的模型，试验共享只读资产，保留每个用户自己的身份、配置和历史。共享前须核验内容 digest、写入方式与实际语音/插件功能；模型目录的全部大小不等于一定可回收的空间。

**同负载算账。** 先固定节点、插件版本、工具集、凭据信任边界和模型工作负载。运行实例数、每实例活动 session 和磁盘上的历史数分别变化。内存预算可从“共享服务固定占用 + 各实例空载基线 + 活动会话增量 + 有界流缓冲”起算，再用整节点实测修正共享页、缓存和并发峰值。

| 量什么 | 怎样验 |
| --- | --- |
| 可用内存与并发密度 | 分别量 0、1、K 个活动 session 的 cgroup 稳态、峰值和工作集，用进程 PSS 解释增量。有中央 Paseo 时计入中央固定值和每工作区/连接增量。核对能否在同一节点以更低 memory request 承载相同业务，无新增 OOM。旧模板默认 request 512 Mi、limit 4 Gi，不能用 PSS 直接扣减 request。[默认配置](../../internal/environment/lifecycle.go) |
| 节点磁盘 | 从冷节点依次拉起第一个实例、同版本第二个实例、第二种型号、升级后两个版本并存。记录 OCI 压缩内容及展开 snapshot、Pod 可写层、程序副本和日志。最终按底层文件系统差值算，共享层只计一次 |
| 实例数据与制品留存 | 分开量 workspace、原生历史、回执、可重建缓存的已用字节；用完整业务周期测增长，逐步增加沉睡历史，测 release 后仍保留的卷。PVC 申请容量单列。registry 的版本和去重层另计，不能用镜像下载尺寸代替节点或 PVC 实占 |
| 对照组 | 业务插件与同功能原生服务以及可完成相同任务的旧开发 Pod 比较。工作区原版/共享版须保留相同终端、审批、历史和插件功能。分别测少量与目标数量的实例，观察启动、更换 Pod、升级回退、断连及长期运行；延迟作为体验指标记录 |

持久型业务插件在创建时接受历史/回执保留期与实例写入预算，保证保留期内的查询和幂等。对采用 local-path 的实例，PVC 申请量不能用作硬配额；插件预算、日志轮换和可用磁盘水位一起控制新 turn 的受理。空间不足时拒绝新 turn，保留既有回执的读取能力。写入中途失败时如实报告未知并停止接新工作，不暗删未到期历史。用接近满盘的卷验证；能向工作区任意写文件的工具还需要底层卷或文件系统配额才能保证硬隔离。[现有 local-path 容量边界](../adr/0020-pi-ephemeral-execution.md)

业务是否值得推广，取决于一台真实节点能稳定多服务多少实例/活动会话，以及单位时间的实际磁盘增长。新设计没有指定统一的 MiB 节省或 p95 毫秒门槛。专项实验保留的进程测量、PVC 申请量都不能替代目标方案的实测。

## 8. 落地顺序与验收

1. **先交付业务路径。** 按模式解耦 GitHub、Paseo 身份和 `:4600` 准入，完成插件登记、服务镜像、实例地址及按需数据卷。自研 Pi 是首个消费者。两个 session 同时运行、调用工具，取消 A、继续 B，清掉空闲对象后分别恢复。断开订阅、重复提交、在模型或工具执行中杀 Pod，再查原回执，验证无自动重放、无跨会话读写。记录空载与活动内存、节点与卷的实占。现有 Pi wrapper 的 `--print --mode json` 服务一次性任务，保留原 inputs/task/collector、签名、终止与收集链。[Pi wrapper](../../agents/pi/execution/wrapper/wrapper.mjs) · [ADR 0020](../adr/0020-pi-ephemeral-execution.md)
2. **用独立发行的型号验证插件边界。** 第三方仓库发布 AP 未内置的型号，走相同登记、控制台选择、创建、通信、release、wake。整个过程保持 AP 二进制、公共 TS、Web 和 CI 版本相同。开发交付再验一个混合组合，例如 Codex 加一个 ACP 工具能在同一 checkout 工作，Pod 重建后仍能分别恢复历史。错误架构、合同或挂载冲突在准入时报错。Claude Code 等其他型号依其制品和适配结果登记。
3. **存量工作区逐实例迁移。** 老实例用保存的组合、Host、Paseo 身份、原卷和 IPC。历史 tag 只有取得可信的发布记录或运行制品身份后才映射到 digest。验证完整组合后再显式更新目标，停止接收新写入、处理在途工作并核对卷与身份。新旧格式均可回读时可切回原 digest；单向格式升级先取得可恢复备份并演练还原，说明将影响哪些新写入。最后一个受支持旧实例退出后，才能删除旧候选登记、型号枚举、旧渲染与发版矩阵；已承诺的专属运维操作须有可用归宿。
4. **验证有状态实例的故障边界。** 首版一个实例、一个 Service、一个写者。优先使用目标 CSI 支持的 `ReadWriteOncePod`；否则在实际存储验证同卷进程独占锁，持锁才可写入并报告 ready。`ReadWriteOnce` 允许同节点多 Pod，Deployment 的 `Recreate` 单独覆盖不了手动删除时的重叠。只有首次创建可以初始化空卷，持锁写入可重入的实例标识与数据格式。恢复时同时核实原卷 UID、实例标识和必要的原生数据；空卷或不匹配时拒绝以旧身份启动。release 保留卷，wake 可恢复地址与原数据；显式 purge 在实例锁内停止写入、校验归属，再删除实例自有资源及凭据，保留共享连接和 Secret。旧实例 ID 不再分配。释放或升级时先摘除就绪、停止接收新 turn、限时等原生任务，未确认的结果按中断或未知处理。有状态实例加容量时为新 session 分配新的独立实例和卷，旧 session 回原实例；禁止把旧 session 随机打给空副本。[Kubernetes 卷访问模式](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#access-modes) · [已有恢复原则](../adr/0018-retire-cp-sessions.md)
5. **按实际开发工作区规模决定是否共享 Paseo。** 比较相同功能下的总内存、节点磁盘、故障影响范围和上游维护成本。只有审批、终端、文件、历史和重连体验可保留，合计节省也值得维护，才推进共享网关。业务插件独立交付无需等待该决定。[开发工作区专项实验](./paseo-execution-design.md#性能对照与实施门槛)
