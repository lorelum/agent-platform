# Paseo 开发工作区的 daemon 架构与拆分实验

状态：提案。源码基线为 Paseo `v0.17.4`（`2b3559b107243306986176b80beb0e779f9fe53e`）与 AgentPlatform `6896022`。

本文研究选择 Paseo 客户端的开发者工作区。部署一个支持多款 Agent 的业务平台，以及业务实例中的插件、并发、内存和磁盘取舍，见 [AgentPlatform 常驻 Agent 运行架构提案](./agent-runtime-platform.md)。

开发工作区先保留可用的原版。在需要降低其成本时，对照三种形态：本地精简原版、共享 Paseo 加 Pod 执行端、共享 Paseo 直连原生端点。后两者沿用原客户端。是否投入改造，依据相同完整功能下所有开发 Pod 和中央服务的总内存、节点磁盘及故障恢复。

## 当下的运行方式

在 AP 里，**Pod 是一个常驻工作环境**，承载工作区、凭据和原生程序。**Agent 是用户在这个环境里创建或恢复的一个工作对象**，一次对话可以有多轮，一个 Pod 可以有多个 Agent。存过历史的 Agent、正在运行的 Agent 和操作系统进程是三个不同的计数。**Paseo daemon** 将客户端的创建、发送、审批、取消和重连翻译成相应原生程序能处理的操作。这里的“网关”指 Paseo 客户端的接入层；AP 另有给模型请求用的 LLM Gateway。

| 版本 | 多个客户端连到哪里 | 选定 Pod 后，谁运行 Agent |
| --- | --- | --- |
| AP `6896022`，生产 `baseline-v2.51` | 共享的 Go 反向代理按 Host 将连接转给该 Pod | **每 Pod 一个完整官方 Paseo daemon**，可打开多个 Agent |
| 历史 `central-v1`，#445 / #446 | 有中央入口和实例准入 | 每 Pod 仍保留完整 daemon。AP 的撤回提交明确记录了这项原因 |
| 历史 `remote-v1`，#447–#452 | Central 接 Paseo 客户端，经内部执行连接选择 resident | Pod 入口调用 `createNativeExecution`，在本地管原生进程与服务。这一版确实拆过，实测资源不能从名称或共用 npm 包推断 |

`remote-v1` 中 Central 的 `WorkerConnection` 主动连接目标 Pod 的 `/execute`。执行连接关闭会触发 resident runtime 的 `close()`。这与普通客户端关闭自己的连接不同。新方案改变两处边界：保留上游负责客户端语义的 `Session`，并把原生进程生存期从中央连接生存期中分离。参见 [AP 回退 #446](https://github.com/lorelum/agent-platform/commit/7b1d2cf)、[旧 resident 启动入口](https://github.com/lorelum/agent-platform/blob/94324f9/workers/resident/remote/resident.ts)、[旧执行连接](https://github.com/OutsrYingq/paseo/blob/b7ed3f11f5e193497279a7aa6fd9050549d05af2/packages/server/src/server/remote-workers/resident-execution.ts) 和 [AP 回退 #452](https://github.com/lorelum/agent-platform/commit/6896022)。

### 从客户端消息到原生进程

1. 用户连接原 worker Host。私网 Traefik 终止 TLS，`NewPaseoVhostHandler` 校验 Host 后通过集群 DNS 直接转发到同名 Service 的 `:6767`，保留 Host 和 WebSocket Upgrade。Worker 的 `resident-start` 初始化卷内目录和配置，`supervisord` 分别启动 Paseo 与独立的 `:4600` 运维 IPC。Paseo 启动前校验只读挂载的身份文件，然后启动官方 `supervisor-entrypoint`。参见 [vhost](../../internal/adapters/httpapi/paseo_vhost.go)、[启动脚本](../../workers/resident/resident-start)、[进程配置](../../workers/resident/supervisord.conf) 和 [Pod 模板](../../internal/adapters/kubernetes/templates/deployment.yaml)。
2. 官方 `supervisor-entrypoint.ts` 持有 `PASEO_HOME` 的 PID lock、更新 readiness，启动并监控 `daemon-worker.ts`。Worker 加载配置并通过 `createPaseoDaemon` 装配 HTTP/WS、AgentManager、AgentStorage、provider snapshot、项目/工作区注册、文件和 Git、终端、插件、调度、语音、Hub、脚本和预览。默认入口已关闭 relay、自动注入 Paseo MCP 与 Web UI。`--no-inject-mcp` 只控制注入，daemon MCP 由自己的配置开关决定。参见 [官方 supervisor](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/scripts/supervisor-entrypoint.ts)、[daemon worker](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/daemon-worker.ts) 和 [bootstrap](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/bootstrap.ts)。
3. 客户端通过 `/ws` 发 `hello`。`VoiceAssistantWebSocketServer` 做版本与认证检查，用已认证的 `principalId` 和 `clientId` 找可恢复连接，建立 `Session`，回 `server_info`、权限和 feature flags。`Session.handleMessage` 做权限判断与请求交付。`send_agent_message_request` 解析 agent ID 和输入，按既有 `messageId`、排队/steer/interrupt 规则交给消息交付和 `AgentManager`。原生 provider 将增量、权限问答、结束结果交回 `AgentManager`，随后通过 Paseo timeline 和订阅送给客户端。重连时客户端恢复订阅，再按 `epoch/seq` 请求 timeline；epoch 不连续时按原契约重取窗口。参见 [WebSocket 入口](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/websocket-server.ts)、[Session](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/session.ts)、[AgentManager](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/agent-manager.ts) 和 [timeline 重连测试](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/daemon-e2e/timeline-reconnect-contract.e2e.test.ts)。
4. Codex adapter 在本地发起 `codex app-server` 管道，使用 JSON-RPC `initialize`、`thread/start` 或 `thread/resume`、`turn/start` 和 `turn/interrupt`，处理原生通知及 provider 发起的审批请求。`turn/interrupt` 的语义与关闭 app-server 进程组不同。OMP 有注入点 `OmpRuntime.startSession`，本地 CLI runtime 用 `--mode rpc` / `rpc-ui`，交互会话固定选 `rpc-ui`，通过 stdio 的换行 JSON 收发 prompt、abort、订阅、host tool 和 extension UI 消息；`ap-omp` 还有本地插件与 SDK runner，读取 Pod 内定义和组装，调用本地工具，维护自己的会话资产。参见 [Codex adapter](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/codex-app-server-agent.ts)、[OMP runtime](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/omp/runtime.ts)、[OMP CLI runtime](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/omp/cli-runtime.ts) 和 [ap-omp provider](../../agents/omp/custom-agent/server/provider.ts)。

`PASEO_HOME` 中的 `server-id` 与 X25519 keypair 是两样东西，前者在原 PVC，后者由独立 immutable Secret 只读挂载。agent 记录、workspace/project 注册等 Paseo 元数据在其原卷，Codex/OMP 原生日志与历史在各自原卷。PTY 由单独 terminal worker 和本地 socket/记录管理，正常 daemon restart 和 Pod 替换有不同恢复边界。Paseo 客户端连接、订阅、活动调用和 Pod 内存只是运行态。CP 的 wake 负责资源恢复；它通过认证的运维 IPC 执行文件与原生 Reload 操作。参见 [身份决策](../adr/0026-paseo-identity-secret.md)、[资源边界](../adr/0018-retire-cp-sessions.md)、[终端进程管理](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/terminal/worker-terminal-manager.ts) 和 [AgentStorage](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/agent-storage.ts)。

启动时，`AgentStorage` 扫描已有记录，原生 provider 会话在使用时恢复。因此回看一百条历史不等于启动一百个 Codex。终端有另一个时机：terminal manager 启动时会尝试接管旧的终端进程，找不到时会预启 terminal worker。AP 的自定义 OMP 插件在发现运行定义和工作区时还会预热一个 Bun runner，未使用则在 15 秒后回收。测量时应分别记录历史数、活跃会话数、是否打开终端、是否刚刷新过插件目录。参见 [终端管理](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/terminal/worker-terminal-manager.ts)、[AgentStorage](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/agent-storage.ts) 和 [AP 插件](../../agents/omp/custom-agent/server/provider.ts)。

### 2026-11-29 现场观测

RKE2 `v1.36.4` 的三个 Ready `baseline-v2.51` 样本，按 Linux `smaps_rollup` 的 PSS 计 MiB。表中数值为进程归因，样本未控制历史规模、连接和在途负载。

| 组件 | Pod A | Pod B | Pod C |
| --- | ---: | ---: | ---: |
| Paseo daemon 主进程 | 168.6 | 176.3 | 166.0 |
| Paseo Node supervisor | 24.8 | 24.4 | 24.4 |
| terminal worker | 27.9 | 32.9 | 28.0 |
| Paseo 插件进程 | 80.4 | 79.5 | 78.4 |
| AgentPlatform 运维 runtime | 63.7 | 63.0 | 62.4 |
| 外层 supervisord | 20.8 | 21.1 | 20.7 |

主进程加 Paseo supervisor 约 **190–201 MiB/Pod**。这是拆出部分的观测上界，须扣掉新执行端、仍需留在本地的能力，以及中央常驻与按 Host 增长的成本。Pod B 另有三个 OMP/Bun 进程，PSS 分别约 250.1、276.5、266.3 MiB。拆 Paseo 不降低原生 agent 本身的用量。`kubectl top` 的工作集在另一轮读取约 401、1157、382 MiB；工作集与进程 PSS 不能直接相减。15 秒采样中 daemon CPU 约 14.0、14.6、14.0 mCPU，未确认三者都处于空闲。

Kubernetes 传输探针从同一 core-01 节点的客户端连同一 Ready Pod，执行非 TTY `/bin/cat` 并回显 256 字节。12 次独立 `kubectl exec` 首回显的样本 P50/P95 为 **222.88/351.15 ms**，同一 `exec` 流上 50 次为 **2.88/5.51 ms**。数值包括 kubectl 与集群认证路径，没有并发、真实 agent、client-go 或直连 Service 对照。它支持将原型设计为每个活跃原生进程复用一条流。另一轮各 60 次预热后的 `/api/health` keep-alive 请求中，Service ClusterIP 直连为 **1.27/2.74 ms**，已建立的 port-forward 为 **3.91/6.44 ms**（P50/P95）。该 HTTP 对照未覆盖 TLS、对话帧、并发或集群容量。

### 原生协议探针

使用 AP 的 lockfile，在隔离的 macOS arm64 临时 HOME 运行锁定程序。测试均未调用模型。

- **Codex `0.169.0`**。stdio 模式完成 `initialize` / `initialized` 和 `thread/list`。同一 app-server 开启 loopback WebSocket 后，两个客户端先后连入，均能初始化和列出线程。另一次启用 `--ws-auth capability-token` 的实验中，无凭据连接返回 HTTP 401。带凭据的客户端成功调用 `fs/readFile` 读取临时工作区的文件，并用 `command/exec` 得到预期的 `echo` 输出。该版本生成的协议 schema 还包含 `fs/watch` 和 `command/exec/resize`。
- **OMP `19.1.1`**。以固定 Bun `1.4.4` 启动 `--mode rpc` 和 Paseo 交互路径使用的 `--mode rpc-ui`，两者均发出 ready，且 `get_state` 均返回对应请求 ID 的成功响应。AP 自定义 `ap-omp` 使用另一套插件和 SDK runner，这个探针只覆盖官方适配器依赖的 CLI 协议。

原生传输和文件、命令能力已由上述探针覆盖。OMP 另有一次原生 daemon 接管验证，见下文。Linux Pod 中的一整轮生成、待审批时重连、两个活跃会话的隔离与旧客户端的历史回读，分别需要在对应组合上验证。

## 方案取舍

| 方案 | 能复用的能力 | 选择 |
| --- | --- | --- |
| 原版 daemon 留在每 Pod，优化启动与常驻 | 原协议、原数据与所有功能。先找语音、插件、provider 和 watcher 的真实常驻成本 | 性能对照与生产回退。若达到同等容量目标，优先保留这条路径 |
| 共享 Paseo + Pod 执行端 | 复用上游会话、权限、消息交付、provider 和事件语义。Pod 保留原生进程与环境相关能力 | 完整开发能力的候选实验。绕开 K8s API 数据面，支持执行连接重建，并保持同一 Pod 单写者 |
| 共享 Paseo 直连 Kubernetes `exec` / `attach` / `port-forward` | 可用无 TTY 的 `exec` 流承载 provider stdio，提供临时命令与诊断 | 做传输对照；不做常驻主链。K8s 子资源提供容器级传输，缺少按 agent 寻址、流重连、结果确认、PTY 恢复和环境级访问语义 |
| 共享 Paseo + Pod 内原生网络端点 | Codex 原生 WS；标准 OMP 原生 daemon 管理 `rpc-ui` 进程，中央接入它的 tunnel | Codex-only 优先试。标准 OMP 已在本机验证重连到同一空闲进程，也可尝试免去自研常驻端。审批重放、`ap-omp` 插件、工作区和长期终端需按组合验收，OMP daemon 本身的成本要实测 |
| 客户端直接使用 Codex / OMP 原生协议 | 原生客户端消费各自的协议和历史 | 适用于不需要 Paseo 客户端能力的独立环境 |

旧 fork 为文件、终端、插件、语音等功能分别实现了大批 `central-*`、`resident-*` 和 `remote-*` handler。新设计复用它的原生进程适配、挂载寻址和双 Host 回退用例，避免再为每个客户端操作各写一次中央版和 Pod 版。历史 WSL 验证没有提供等负载的集群内存对照。参见 [旧 fork 执行面](https://github.com/OutsrYingq/paseo/blob/b7ed3f11f5e193497279a7aa6fd9050549d05af2/packages/server/src/server/remote-workers/native-execution.ts)、[总体设计 #441](https://github.com/lorelum/agent-platform/issues/441) 和 [验证记录 #443](https://github.com/lorelum/agent-platform/issues/443)。

## 共享 Paseo 的候选运行结构

```mermaid
flowchart LR
    C1[桌面客户端] --> V[按原 Host 接入]
    C2[手机客户端] --> V
    V --> P[共享 Paseo]
    P -->|实例准入| A[AgentPlatform CP]
    subgraph HA["Pod A · 工作区 A"]
      WA[精简执行端] --> CA[Codex 会话]
      WA --> OA[OMP 会话]
      WA --> FA[本地文件和终端]
      MA[运维 runtime] -->|定向 Reload| WA
    end
    subgraph HB["Pod B · 工作区 B"]
      WB[精简执行端] --> CB[Codex 会话]
      WB --> OB[自定义 OMP 会话]
    end
    WA <-->|A 主动建立的双向连接| P
    WB <-->|B 主动建立的双向连接| P
    A -->|现有运维 IPC| MA
```

图中两个 Pod 都使用完整功能组合。原版实例仍由入口直接转到其独立 daemon。在原生路径中，中央可直连 Codex app-server；标准 OMP 则可尝试由它自带的 daemon 提供进程控制和字节通道。这两条路径都在共享服务内适配 Paseo，图中的运维 runtime 仍独立。

**中央 Paseo** 向客户端提供一个监听入口，按准入后的 `HostBinding` 组装和缓存一份 Host 上下文。认证、`Session`、`AgentManager`、消息交付、timeline 投影、客户端订阅和关闭码沿用 Paseo。该 Host 的 schedule 与 Hub 调度由同一上下文的上游服务运行。公共依赖如协议 schema、静态资源和可安全共享的语音模型可按进程复用；provider snapshot、AgentManager、权限、watch、订阅、下载 token 和 client receipt 按 Host 隔离。上下文在首次授权接入或离线任务调度时加载，每 Host 单次并发初始化。没有离线职责、在途调用和连接引用的上下文可以回收并从原卷重建；先记录每 Host 的常驻斜率再决定是否需要回收策略。

以“用户批准一条命令”为例，中央 Paseo 知道是谁、在哪个环境、是否有权答复；Pod 的 Codex adapter 知道原生程序正在等哪一个请求 ID。用户在手机上点“允许”，中央只发送这个 Agent 的审批答案。adapter 把答案写回原来的 app-server，命令在 Pod 的工作区、用 Pod 的凭据执行。另一台客户端重连时，中央沿用同一份会话状态。这个过程只需要一处解释 Paseo 客户端协议，一处解释 Codex 原生协议。

**Pod 执行端** 初版采用现有 Node 24，将代码限制在生产执行需要的模块，避免为了换语言重写 OMP 和插件。由现有 `supervisord` 单独托管。它持有原卷单写者锁、task 与进程组、native stdio/PTY、相邻文件读取与写入、可恢复回执，复用本地 provider 启动配置、managed-process 清理和插件宿主。它保留本地的 `AgentClient` / `AgentSession` 以及原生 codec；所需本地能力比完整 `Session`/`AgentManager` 和 HTTP 入口小，内存收益以原型为准。无终端的 Pod 可在第一条终端操作到来时启动 `terminal worker`，需要 detached terminal 的环境由原终端所有权和回收机制保留。`ap-omp` 插件及实际 Agent 进程留在 Pod，其服务端启动只在插件已启用且有提供者发现、插件生命周期或后台任务需求时发生。

AP 现有运维进程的 PSS 约 62–64 MiB，也是一个可想到的宿主。但把交互执行塞进 `:4600` 会让一次 provider 或插件崩溃连带中断配置维护，也会把调用用户 Agent 的入口混进 CP 运维契约。首轮保持进程隔离；如果原型显示新 Node 基础开销抵消了收益，再比较同进程、分入口的做法及其恢复代价。参见 [现有进程托管](../../workers/resident/supervisord.conf) 与 [ADR 0018](../adr/0018-retire-cp-sessions.md)。

**CP** 继续管理已接受运行目标、当前 Ready Pod、owner、资源与原有运维状态。vhost 复用已有 Host 验证，只按稳定的期望态选择 `standalone` 或共享 Paseo，路由表来自 CP 已接受目标；切换中拒绝接入。中央的私有准入接口完成目标核对和续期，不接收 agent ID、prompt、流、进程句柄或工作区路径。静态路由、中央服务和网络策略沿用 infra-gitops，worker 的 Service 与运行模式随固定组合渲染。Released 实例依旧由 CP 显式 wake。新 Pod 的 readiness 检查本地执行端是否验证原卷、Secret、固定组合和 IPC。中央另核对当前执行连接与本地 ready 状态再对外服务，避免中央故障使所有 Pod readiness 失效或造成准入依赖环。

中央组装要求配置、日志、工作目录和缓存键都来自已验证的 Host。`process.env`、当前目录和宿主 hostname 等值由 Pod 提供或留在 Pod，中央不能用 process-global 值代替任一 Host 上下文。仅协议定义和与用户状态无关的依赖按全局共享。

### 代码落点与最小接口

以下为接口草图，文件位于 Paseo 上游兼容分支，名称为建议。先由真实 Codex 路径决定提取范围。保留 `createPaseoDaemon` 作为单机组装入口，并让它和 `createSharedPaseo` 共用从 `bootstrap.ts` 提出的 `createHostRuntime`，后者集中装配授权后的 agent、状态和工作区服务。`websocket-server.ts` 在 `hello` 前先从可信路由锁定目标 Host，准入后由该 Host 的 WS 会话表恢复或创建 `Session`。上游的 `sessionConnectionKey(principalId, clientId)` 缺少 Host 维度；若所有 Host 共用一张表，同一台 Desktop 在两个环境中以 owner 连接就可能碰撞。保留每 Host 一张表，同时让两个环境使用相同 clientId、workspaceId、agentId 做回归。在 `SessionOptions` 和 `AgentManager` 上把真正依赖本地文件/进程的具体类型收窄为所用方法。既有单机依赖直接实现这些接口。禁止每增加一条客户端 RPC 就为远端另写一份 handler。

- `server/agent/providers/` 保持 Codex 和 OMP adapter 在 Pod 内。它们已经拥有 JSON-RPC/RPC 初始化、请求相关 ID、未完成审批、native 恢复和子进程关闭。Codex 的 `CodexAppServerProcessPort` 返回本地 `ChildProcess`，跨 Pod 边界放在它上方的 `AgentClient` / `AgentSession`，可直接复用两个 adapter。目录查询、模型/profiles、`CODEX_HOME`、`ap-omp` 和原生工具挂载也使用同一 Pod 的 provider。共享端只消费经校验的能力元数据、`AgentStreamEvent` 和上游调用结果。
- `server/agent/providers/remote-agent-client.ts` 用同一组 schema 实现远端 `AgentClient`。中央 provider registry 为该 Host 注入这个 client；standalone 仍组装本地 client。`RemoteAgentSession` 从 open 响应和有序状态更新维护 `describePersistence()`、`getPendingPermissions()` 等同步快照；只在状态可证明时返回它们。缺序列时先重取快照，失败则中止这次依赖同步状态的操作，避免把未知权限转换为空。显式 turn、steer、interrupt、settings、权限答复和 close 复用同一 `AgentSession` 语义。未实现的方法在 host 能力协商中明确缺席。
- `server/host-runtime.ts` 收窄 `AgentStorage`、`ProjectRegistry`、`WorkspaceRegistry` 等对调用方暴露的接口。执行端把原有序列化、原子写入及历史适配组装在同一 owner 下。仓库根目录识别、Git/worktree、文件/下载、PTY、脚本及本地预览沿现有服务边界分组；中央保持对应客户端协议与权限判断。查询与分页留在拥有数据的服务内，避免逐文件 `stat` 或每一事件来回查询。`server/resident-entry.ts` 只装配被选中的 provider、本地状态、插件和受限运行接口。

```ts
// Paseo 上游兼容分支。草图省略既有 codec、权限模型与其他 provider 方法。
type HostBinding = Readonly<{
  workerId: string; podUid: string; serverId: string; targetRevision: number;
}>;
type SessionRef = Readonly<{ bootId: string; handle: string }>;
// AgentId 是所在 Host 的 Paseo Agent 标识，独立于原生 thread/session ID。
type OpenNative =
  | { kind: 'create'; agentId: string; config: ProjectedAgentConfig; options: AgentCreateSessionOptions }
  | { kind: 'resume'; agentId: string; persistence: AgentPersistenceHandle;
      config: ProjectedAgentConfig; options: AgentResumeSessionOptions };

type NativeEvent = { seq: number; event: AgentStreamEvent };
interface NativeAgents {
  open(input: OpenNative, operationId: string, signal: AbortSignal): Promise<OpenedSession>;
  lookupLive(agentId: string, signal: AbortSignal): Promise<OpenedSession | null>;
  inspect(ref: SessionRef, signal: AbortSignal): Promise<NativeSessionSnapshot>;
  events(ref: SessionRef, afterSeq: number, signal: AbortSignal): AsyncIterable<NativeEvent>;
  startTurn(ref: SessionRef, input: TurnStart, signal: AbortSignal): Promise<{ turnId: string }>;
  interrupt(ref: SessionRef, signal: AbortSignal): Promise<void>;
  answer(ref: SessionRef, requestId: string, answer: AgentPermissionResponse): Promise<AgentPermissionResult | void>;
  close(ref: SessionRef, signal: AbortSignal): Promise<void>;
}
interface ResidentHostPorts {
  native: NativeAgents;
  agents: AgentRecords;
  workspace: WorkspaceServices;
}

// 中央组装。standalone 注入本地 AgentClient 与本地状态服务。
const grant = await authority.admit(canonicalHost, hello, signal);
residentLinks.requireCurrent(grant.binding);
const ports = bindResidentHostPorts(grant.binding, residentLinks);
const host = await getOrCreateHostRuntime(grant.binding, () => createHostRuntime({
  binding: grant.binding, ports,
  makeProviderClient: (provider) => new RemoteAgentClient(provider, ports.native),
}));
await websocketServer.acceptHello(ws, hello, host, grant);

// Pod 接受 native.open 后，从批准的 provider 注册选择本地 adapter。
return sessionTable.openOnce(input.agentId, operationId, async () => {
  const config = resolveSessionConfig(input.config, trustedWorkspace, localProjection);
  const provider = localRegistry.forProvider(config.provider);
  const launch = resolveLocalLaunch(input.agentId, config, localProjection);
  return input.kind === 'resume'
    ? provider.resumeSession(input.persistence, config, launch, input.options)
    : provider.createSession(config, launch, input.options);
});
```

`ProjectedAgentConfig` 只传选定 provider、工作区引用、模型和可序列化的已批准选项；Pod 从本地装配还原 `AgentSessionConfig` 与 launch context，包括实际 cwd、MCP 与环境。生产结构不把任意用户输入当作启动选项。共享调用对权限敏感的 operation 必须显式携带当前用户、schedule、Hub 或 maintenance 对应的 grant 作用域；缓存的 Host services 只保存绑定与执行连接，不绑定第一位来访者的凭据。`OpenedSession` 返回 `SessionRef`、`NativeSessionSnapshot`、当前事件游标和已启用的原生能力。`TurnStart` 复用 `AgentPromptInput`、可序列化选项和已有 `clientMessageId`，服务端从 Host、agent 和请求 ID 生成稳定操作键。执行连接按模块声明判别联合，例如 `native.open/inspect/startTurn/events/interrupt/answer/close`、`agents.read/upsert`、`checkout.status/subscribe`、`terminal.open/attach/input/resize`。一条连接复用多个会话，二进制 PTY/文件流沿有界分块与背压走。慢订阅得到 `gap` 并按上游契约重取。已有 `ws`、严格 schema、明确协议版本足够承载这些接口。launch env、命令前缀、插件函数和 PID 保持本地类型，执行端不会接收任意 argv 或全量环境变量。显式终端仍能执行 shell，由既有终端权限控制。

### 目标路径与失败行为

1. 执行端用专有 mTLS 主动连接中央私网入口并登记自身。注册身份须能证明具体 Pod 的代际，例如由 CP 以受信任的 Kubernetes 观测绑定目标凭据和 UID；同一实例共享的旧证书加一个自报 UID 不构成证明。CP 核对已接受实例、当前 Pod UID、卷内 `server-id` 与目标修订，允许中央按 `HostBinding` 认领此连接；新目标替换旧连接。原 Host 的 `hello` 经现有私网入口到中央，CP 再核对独立密码、owner 和同一 Ready 目标，签发短期授权。签名绑定 `{workerId,podUid,serverId,targetRevision,principalId,permissions,purpose,expiresAt}`。连接与用户授权分开，中央复用连接时按调用附上有效授权，执行端校验签名、绑定、用途和该操作权限。长期流以相同权限续期，撤销或到期停止交付。`sessionPermissions` 只缩小授权。客户端的 `clientId`、`agentId`、`cwd`、`handle` 和下载与预览令牌均在当前 Host 解析。`server_info` 回原 `serverId`、版本、权限和实际能力。
2. `Session` 正常处理 `send_agent_message_request`。若 agent 尚未打开，`AgentManager` 从该 Host 原记录恢复 `provider/sessionId/cwd`。中央 `RemoteAgentClient` 发送 `native.open`，Pod 解析原工作区记录与规范化路径，在 `/workspace` 或配置并接受的 worktree 根校验实际落点，再核对固定组合，调用同一个 Codex adapter，使它在本地启动 `codex app-server`，完成 `initialize` 和 `thread/resume`。`AgentManager` 接着走 `RemoteAgentSession.startTurn()`，本地 adapter 发送 `turn/start`。原生增量和审批通知先由现有 adapter 解释为 `AgentStreamEvent`，中央用原 timeline、订阅与权限逻辑分发。审批答复和取消分别调用该会话的 `respondToPermission` 和 `interrupt`，与原生进程生命周期保持一致。读取历史继续使用上游 history-only 模式，避免自动开启交互 turn。模型请求及工具执行留在 Pod，读取现有卷、Gateway、Secret 和用户配置。
3. 同一 `messageId` 由 Paseo 原消息交付规则关联到对应执行。为了在中央断线后区分“未派发”和“已进入原生进程”，执行端在有副作用的启动/提交写入前，用稳定 operation ID 在原 Paseo 卷记入 `accepted`，再记录可证明的 native turn、已完成结果或 `unknown`。复用上游消息/创建回执的现有 ID 和格式，执行记录只补足跨进程结果核对，可独立读取。相同 ID 命中完成记录直接返回；如果进程崩溃发生在落盘与原生确认之间，只能核对 native history，无法证明时返回 `unknown`，不自动重发。同一 `operationId` 对应不同请求内容时拒绝，两个客户端同时写同一原生会话仍沿已有单写语义。普通 read、订阅、输入字节不做每条落盘。结果的事实来源仍是 provider 原生历史与 Paseo 原卷记录。
4. 客户端断线保留原重连宽限窗口。中央进程或传输断线时，Pod 继续排空原生 stdout/stderr 并处理已开始任务，按每流上限保留增量，避免管道堵死。中央重新获准入后绑定同一 Pod UID 和同一执行端 `bootId`，从原卷的 Paseo Agent ID 调 `lookupLive` 取回仍在 Pod 内的句柄、待审批项和游标，绑定现有 adapter。中央保留了已消费游标时按 `afterSeq` 续读；中央进程重启丢失游标时，以原历史加执行端状态重建客户端 timeline。仅读历史走 history 模式，恢复活跃交互先查同一 Agent 的运行句柄，避免对同一 app-server 再次 `initialize` 或创建第二个会话。发生缺口时以回执和原历史重建 timeline，按原契约处理 epoch reset。只读形状、事件序号与同步快照按协议显式定义，`AbortSignal`、订阅回调和 `AsyncIterable` 留在本地，用 cancel / subscribe / unsubscribe 消息传递对应效果。原流程应答期间断线的审批在同一 boot 内重取正在等待的请求，不默认批准。授权到期立即停收新操作与敏感流，撤权后的进程由明确的撤销执行或 CP 生命周期操作停止，避免把短暂断线误当停止请求。
5. 仅 Pod 或执行端重启意味着旧内存句柄失效；应用停止正常清理 process group，重启后对残留进程执行原有归属核对与回收。对未确认回执返回未知，允许用户从原 history 继续，不能声称原活跃 turn 仍在。旧的 Pod UID 或 `bootId` 拒绝 attach 和 mutation。`not_found`、`forbidden`、`target_changed`、`unavailable`、`gap/unknown` 各自映射到现有 Paseo 错误与重连语义。撤销、关闭或失败时释放 socket 引用与订阅，正常取消走 provider 原协议；只有关闭会话、超时清理或显式停止才终止对应子进程。共享 Paseo 重启会同时中断已迁移客户端连接，这一影响需在双 Host 验收中量化。

### 本地状态、离线工作和 CP 运维

| 数据 | 权威所有者和保存位置 |
| --- | --- |
| 环境固定组合、已接受运行目标、资源归属和 Ready Pod | CP DB 与 Kubernetes 观测；准入只短存派生授权 |
| Paseo `server-id`、配置、agent 记录、创建/消息回执、workspaces/projects、调度与插件设置 | 原 `paseo-home` PVC；同一时刻由该 Pod 的 daemon 或执行端唯一负责写入。中央使用同一格式，通过 Host 服务读写，不挂载所有卷 |
| X25519 keypair、worker 密码和原有模型/工具凭据 | 现有专用 Secret 或已批准的原生认证目录规则；私钥和 provider 凭据仍在原有 Pod 身份边界。当前私网直连 relay 已关闭，若支持需要私钥的身份功能，由所属 Pod 完成相应运算 |
| 原生历史、插件会话、工作区 | 对应原生卷，provider/插件照旧读写。中央只获取按 Host 授权的结果 |
| WS 会话、provider 目录缓存、订阅、timeline 投影 | 中央按 Host 隔离的内存，按上游协议重建。Pod 本地持有执行句柄、流窗口，并在原卷补充必要执行回执 |

离线 schedule 和 Hub 需要独立授权用途。原有启用的 Host 调度与 Hub enrollment 留在各自原卷。启动与重连时，执行端报送经本地配置验证的离线职责类型；中央还在启动时与 CP 的已迁移 Ready Host 清单核对，开始或停止相应 Host 服务。中央取得该用途的短授权后才读取该 Host 所需状态并启动上游服务；有效授权和当前目标是触发前提，owner/client 断开不阻止已配置的离线调度。released、迁移、撤权均拒绝触发。客户端 lease、调度和 Hub 资格分别核对。需要在启动时使用的已注册插件必须参与该 Host 的冷启动，不把整个插件 runtime 一律延迟到 UI 首开。

`cmd/control-plane` 的 `workerops.ManagerRegistrar` 仍连接原 `:4600`，校验原 IPC token、版本和 runtime 实例。IPC 消费方依旧在 Pod 更新或核验 owned 配置、Skill、指令和 MCP。原版组合用 `connectLocalPaseo()` 连接 `127.0.0.1:6767`。新组合在同一组装入口提供 `ReloadClient` 的 `fetchAgents`、`fetchAgent`、`refreshProvidersSnapshot`、`listProviderModels` 和 `refreshAgent`。它通过 Pod 内 Unix socket 请求该 Pod 执行端。执行端使用独立 maintenance 授权与中央对应 Host 上下文调用这组操作。Pod 已有的双向连接传递该操作。没有用户来访时，maintenance 准入同样可以初始化这个 Host。Unix socket 和私网入口均只接受列出的定向操作，用户 WS 无法借用 maintenance 授权。

既有 `reloadProvider` / `reloadSessions` 继续排除归档、internal/background 和子会话，并在执行前再次确认目标与投影代际。中央不可用或 Pod 变更时保留原文件效果，原生结果回 `unknown` 或 `partial`，超时不重发。CP 不建会话表或参与查找原生 PID。参见 [本地客户端](../../workers/ops-runtime/src/paseo/client.ts)、[reload 约束](../../workers/ops-runtime/src/paseo/reload.ts) 和 [IPC schema](../../contracts/ipc/worker-ops.schema.json)。

## 能否取消 Pod 内的专用执行端

纯 K8s 原型可在隔离命名空间直接跑真实原生请求，判断省去常驻执行进程的收益。中央的 transport adapter 先查已准入的固定 Pod 及 UID，再由本仓版本的 client-go 为一次 provider 进程开一条 `remotecommand` 流，固定容器名及 argv，关闭 TTY，保留独立的 stdin/stdout/stderr 和退出码。Codex 只传 `codex app-server --listen stdio://`，OMP 使用 `omp --mode rpc` 或现有的 `rpc-ui` 参数。adapter 复用原生初始化与帧解析，收尾关闭 stdin 和 stream，计时分别覆盖 API 层建流、原生握手、第一条响应与增量帧。动手之前按照目标集群版本验证 WebSocket 支持及升级失败处理。Portal/用户发来的 cwd 和配置由固定启动逻辑校验，原型也不接受全量命令文本。这个实验分别验证创建、读取与基本生成，断流时状态按未知处理。

`exec` 每次打开会启动新进程，流句柄没有恢复 API，半关闭 stdin 或流中断可能结束 provider。`attach` 可以接容器主进程的 stdio，受 `stdin` / `stdinOnce` 约束，无法选择同一容器里多个已在执行的原生会话。`port-forward` 能把已存在的端口接到中央，Pod 替换或连接退出时须重建，且仍需要本地程序将 OMP stdio、PTY 和文件操作暴露为端口。Kubernetes 的 Pod API 不提供任意工作区文件读写。`kubectl cp` 实际使用 `tar` 和 `exec`。这些能力可以组合成传输原型，要恢复活动 turn、审批、PTY 和 stream offset，仍需一个保留本地句柄及可恢复状态的 owner。参见 [Pod API](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/)、[exec](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_exec/)、[attach](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_attach/)、[port-forward](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_port-forward/) 与 [cp](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_cp/)。

K8s 流经 apiserver 与 kubelet。纯 K8s 原型使用专用 ServiceAccount、独立 namespace Role 和精确 Pod 名，核对运行版本要求的 `get` / `create` 权限；URL 按 Pod 名寻址，没有 UID precondition，先查 UID 无法完全消除同名重建与接入之间的竞态。直接执行端路线继续保持 worker 不挂 API token。它用专用 mTLS、Host/Pod 绑定和 NetworkPolicy 限定东西向连接；agent 无到全局中央管理入口、其他 Pod、CP 凭据和 API streaming 权限。执行路径仍以容器为隔离边界。同一 worker 的原生 agent 与其执行端共享现有信任域。参见 [Pod exec/attach 资源寻址](https://github.com/kubernetes/kubernetes/blob/v1.36.4/pkg/registry/core/pod/strategy.go) 和 [Kubernetes feature gates](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/)。

若产品只要求提交一次任务、等待退出、收集产物，原生进程可以直接成为容器入口，由 Kubernetes Job 管理，无须在 Pod 中另置交互 worker。AP 已有独立的 [Pi 临时执行路径](../../agents/pi/execution) 和 [ADR 0020](../adr/0020-pi-ephemeral-execution.md)。把常驻环境改成每 Agent 一个 Pod 则会改变题目的约束：同一工作区多 Agent 共用的文件、PTY 和进程命名空间需要重新安排，且“客户端按原 Host 重回同一环境”的语义要单独实现。

**Codex-only 可以优先尝试零自研执行端。** 让现有 `supervisord` 托管一个启用原生 WS 鉴权的 app-server，在 Pod Service 上只向共享 Paseo 开放。原 AP Service 只有 Paseo `:6767` 和运维 `:4600`；此处的 Codex 端口是拟议组合的唯一 Agent 交互路径。中央将 Codex adapter 中的进程启动换成 WS transport，复用其线程、turn 与事件映射。原 adapter 还直接读 `CODEX_HOME`、查询安装和模型、按 Agent 组装环境，这些调用必须逐一改为原生接口或该组合能证明的固定配置。一个常驻 app-server 的启动环境会被多个 thread 共享，需要验证不同 Agent 的工具、MCP、凭据和工作目录隔离。用该 listener 实际占用与空闲时按需启动的原版作对照。参见 [AP Service](../../internal/adapters/kubernetes/templates/service.yaml) 和 [现行拓扑约束](../adr/0002-worker-runtime-appserver-topology.md)。

Codex 的上游固定版本测试覆盖 `thread/resume` 重放待处理的命令执行和文件修改审批，可以沿用这套原生行为。AP 仍需用实际客户端覆盖中央在审批期间退出、重新认证和重复答复。参见 [上游审批重放测试](https://github.com/openai/codex/blob/rust-v0.169.0/codex-rs/app-server/tests/suite/v2/thread_resume.rs#L5925)。

文件可先走验证过的 `fs/readFile`，一次性命令可走 `command/exec`。持久终端有具体差距：Codex 该版本的 `connection_closed` 会终止属于断开连接的活动 command/exec；Paseo terminal worker 则支持 daemon 重启后接管 PTY。已有 Paseo 工作区记录和客户端历史也有自己的格式。把这条组合用于原型时，中央按 Host 保存并验证原有元数据的兼容读写（例如经已鉴权的原生文件 API 访问该实例的原卷，并保留原子写入和单写者），再验证断线后的活动 turn 与审批。真实用户依赖 detached PTY 或 Pod 插件时，选精简执行端组合。参见 [Codex 固定版本的命令生命周期](https://github.com/openai/codex/blob/rust-v0.169.0/codex-rs/app-server/src/command_exec.rs#L388) 和 [Paseo 终端管理](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/terminal/worker-terminal-manager.ts)。

通过 Codex 的 `command/exec` 也可以尝试在 Pod 中启动 OMP 的 stdio 进程。这会令 OMP 的生命周期依赖中央到 Codex 的连接，且 OMP-only 组合也必须运行 Codex；不适合作为 AP 的通用传输层。

**OMP 自带的 daemon 能做什么。** 锁定的 OMP `19.1.1` 有按用户启动的 daemon，默认走本地 IPC，可配置 TCP。它通过自己的 hello/token、open 和 attach 管理进程，能给同一进程再次建立字节通道；Paseo 的交互 adapter 则期望直接读写 `rpc-ui` 的 JSONL。源码中通用 proc tunnel 把 stdout 和 stderr 送入同一字节流，且客户端断开会释放 lease，进程存活取决于 unit policy。这使它成为可复用的原生进程管理候选。接入仍需验证 ready 与审批的恢复、日志与协议帧的分离，以及能否把原生的通用进程权限限制在目标 Host。它也不承载 AP 的 `ap-omp` 插件契约。参见 [锁版 OMP daemon 协议](https://github.com/can1357/oh-my-pi/blob/v19.1.1/packages/coding-agent/src/daemon/protocol.ts)、[proc tunnel](https://github.com/can1357/oh-my-pi/blob/v19.1.1/packages/coding-agent/src/daemon/units.ts) 和 [Paseo 的 OMP adapter](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/providers/omp/agent.ts)。

在锁定版本的本机 loopback 探针里，给 OMP daemon 一个独立临时 HOME 和 token，以固定模型名、占位凭据和未监听的 loopback 模型地址启动 `rpc-ui --no-session`。首次 open 创建 unit，attach 收到 ready，`get_state` 成功。关闭控制连接与数据通道后，用同一 identity 再 open 返回既有 unit，第二次 `get_state` 成功；两次的 **unit ID、进程 PID 和 OMP session ID 全部相同**。这证明 OMP 的原生进程能跨这次断线存活。另一轮移除模型配置后，启动诊断确实以非 JSON 文本进入 tunnel，进程在 ready 前退出。空闲重连无需重建原生进程，但中央 adapter 必须区分首次 ready 与再次 attach；期间错过的 `rpc-ui` 事件及未答复的交互不能只靠 `get_state` 推断。按实际需要测断线窗口、活动 turn、stderr 分离、跨 Pod 与该 daemon 的额外 PSS。仅使用标准 OMP、能覆盖这些要求的环境，可与 Codex-only 一样省掉自研常驻代理。

**上游已有的进程启动扩展。** 官方源码 `d8e9a3995` 提供 `PluginLaunchWrap`，覆盖支持它的 provider、终端创建和部分 worktree 命令。原型若允许升级 Paseo，可用这一扩展接固定的远程启动器，减少修改各 provider 启动代码的范围。该扩展要求 launcher 位于 daemon 主机，provider 可用性和 catalog 探测等仍在外层。它解决“在哪里启动命令”，Host 数据隔离、远程文件与断线接管依旧要验证。AP 锁定的官方 `v0.17.4` 未提供这套 hook。参见 [上游启动扩展文档](https://github.com/getpaseo/paseo/blob/d8e9a39953060c7dba078f1b2211d62d32f06632/public-docs/plugins/hooks.md)。

## 兼容与迁移

| 场景 | 接入要求 |
| --- | --- |
| Desktop、官方 Web、CLI/SDK | 原 Host、密码、`serverId`、Origin/Host 检查和 WS 版本协商。用与生产同版客户端完成新增、历史、发送、取消、权限答复、订阅与重连；健康、下载和插件 bundle 对应的 HTTP 路径同时验证 |
| Codex / OMP / `ap-omp` | 用真实 Data Plane 验证 models/modes、已有原生历史、resume、首次消息、增量、权限、取消。加测 `ap-omp` 工具、运行定义、插件 UI、子 Agent 与 AgentPlatform 注入项；插件生命周期钩子可在无客户端时触发 |
| 工作区、Git、文件、终端和预览 | 已使用的 worktree 创建/清理、路径检查、下载、流式文件和原生 Git 登录按所属 Host 执行。终端断线重连而不中断 PTY。预览 Origin、Cookie 与授权独立验证 |
| 调度、Hub、MCP、语音与未验证插件 | 按环境所用能力做对应验收。中央为缺失功能提供上游可识别的能力值或明确错误；依赖该功能的环境保留 standalone。对已经假定能力存在而无功能门控的原客户端，兼容前不迁移该客户端使用的 Host |

1. **纵向原型。** 在 fork 对准官方 `v0.17.4`，先提取单机与共享可共用的 Host 组装。首轮在专用命名空间固定两个测试 Host、组合和凭据，并行测按需加载的原版与 Codex 直连。标准 OMP 已有原生进程复用证据，其跨 Pod 对照应先于自研进程管理。完整准入、调度与迁移只在首轮有收益后接入。拿两个隔离 Host 跑 Codex 的模型目录、建会话、第一条真实消息、续聊、审批及中央中断后的结果核对。确认最小 provider/文件状态模块没有导入完整 server 入口。用相同两台 worker 对比原版、原地瘦身和纯 K8s transport，产出按进程及按 Host 的取证，不接生产流量。
2. **形成可替换组合。** 若原型达标，补齐真实 `Codex+OMP+ap-omp`、文件/PTY 与既有平台 reload。原地模式与新模式共用的代码保留在同一个上游兼容分支，中央与执行端从同一 SHA 构建。镜像准入与渲染复用固定组合路径，原有 standalone 入口定义为兼容目标。同一 PR 内不依赖在 AP 里手写一套新会话协议。上线前，对仍用调度、Hub 及插件能力的环境核对离线用例。
3. **按实例划拨。** 记下实例已接受组合、worktree 根、原 Service 及 `server-id`、各 PVC/UID 和 identity Secret 引用。保留上一步可读记录的 standalone 镜像。暂停此实例新接入与后台调度，等待或由用户显式停止活动任务，经目标一致性检查断开旧链路。沿现有 Recreate 路径确认旧写者退出，再启动执行端并核对原卷、原身份与当前 Pod UID；CP 在其就绪后才启用新路由。接受目标须记录原运行态证明的 `serverId` 和身份资源 UID、组合修订；新端只读在原卷核对该 ID，不因缺失或读错创建一个新的。迁移期间路由失败可辨识，不能到另一 Pod 或自动创建空历史。已有 released 实例保持零副本，预选新组合仍交由显式 wake 收敛。
4. **按实例回退。** 用仍同时识别两种组合的 CP 暂停路由、撤销旧目标授权并停止该执行端，确认写入结束后换回原组合和 Service 监听。中央未写自己的会话数据库，标准历史保留原格式。补充执行回执使用独立文件命名，不重写已有 schema。验收必须覆盖旧 daemon 能读新路径新写历史、同一 Host 原配对、原 PVC 内容及 A 变更时 B 的客户端与任务不受影响。只有所有保留目标都能运行新模式且约定回退窗口结束，才考虑删除旧模式的分支；standalone 是未覆盖功能和版本的兼容入口。

现有 `workers/resident/supervisord.conf` 的官方 Paseo supervisor、完整 daemon 和 `:6767` 探针仅由远端组合替换。远端组合保留既有 `resident-start` 装配、`supervisord`、运维 IPC、同一身份和卷。CP 接入改动集中在现有 vhost、K8s renderer 和已接受 target 的私有准入，SDK、HTTP 公共 API 和 IPC schema 沿用已有入口。共享模式的原型若停止，撤掉该组合与私有准入即可。历史 #452 的复盘说明，应在首次启用共享组合之前证明精确镜像回退路径。

## 性能对照与实施门槛

**原地瘦身对照。** v0.17.4 启动了 built-in 插件和启用的配置插件，`pluginsEnabled=false` 并不跳过 bundled 插件发现。Provider registry 静态 import 多个 adapter，bootstrap 的 `createAgentProviderRuntime()` 启动 OpenCode bridge，不能把关闭 provider 与零模块/监听等同。默认 Dictation 开启、Voice Mode 关闭，`speechService.start()` 在监听后初始 reconcile，实际下载/加载取决于配置和模型目录。先分别对照实际插件、语音设置与 provider，按堆/进程证据延迟加载未用模块，无需把整个 daemon 延迟到第一次 `hello`。关闭/延迟插件之前要验证其 provider catalog 和注册的后台职责。参见 [PluginService](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/plugins/index.ts)、[provider runtime](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/provider-runtime.ts)、[provider registry](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/agent/provider-registry.ts) 和 [speech 配置](https://github.com/getpaseo/paseo/blob/v0.17.4/packages/server/src/server/speech/speech-config-resolver.ts)。

延迟启动完整 daemon 对很少使用且无离线职责的 Pod 有价值：连接到入口或本地运维时触发唯一 owner 启动，readiness 与第一次 `hello` 必须明确区分。大量探针会使朴素的 socket activation 立即失去意义。已启动的进程不会因此降内存；空闲自动退出必须知道 schedule、Hub、插件回调、终端、待审批与后台进程是否仍需运行，不能从没有 WS 连接推断。单进程前台入口只消除一层实测约 24 MiB 的 Node supervisor，且要保留 PID lock、ready、restart/shutdown intent、停止预算和 PTY 回收。真实收益较小时维持官方进程模型。

**同负载测量。** 在同一 Linux 镜像、同一节点、同等锁版和 PVC 数据规模，对照 A 原版，B 原地瘦身，C 共享 + 执行端，另测 D K8s 传输、E 原生端点（Codex WS、标准 OMP daemon 分开统计）。分别跑空历史、典型与较重历史，覆盖冷启动、待连接、仅连接、Codex/OMP 活动 turn、插件/PTY/文件流、中央重连。先在 1/2/8 个 Pod 做功能与归因，再在预计实际规模和峰值并发取样。记录 `PSS`、容器 cgroup memory.current/峰值及工作集、CPU、启动 ready、首条消息端到端和第一增量、稳态流尾延迟、回退与重连耗时。明确中央进程固定成本、每个 Host 增量、执行端成本、加载的 terminal/plugin 与 agent 的独立数据。报告各分位样本量；真实模型实验用固定上游或同一响应夹具，区分模型耗时与基础设施耗时。

| 验收项 | 首轮实验目标，可按基线校准 |
| --- | --- |
| 容量 | 比较同功能下所有工作区及中央服务的 cgroup 稳态和峰值、可调度密度、节点磁盘增量及升级时双版本占用。PSS 用于进程归因，终端、插件和原生 Agent 的成本单列 |
| 交互 | 核对协议事件顺序、最终回复、跨 Host 的公平与重连体验。记录已建连接、冷连接、首个原生进程启动和第一增量的延迟分位；可接受的毫秒差异不单独淘汰候选 |
| 故障 | 共享进程重启保留仍在运行的同 Pod 原生任务，恢复后同 `messageId` 不产生第二次模型调用。授权撤销、慢消费者、日志/下载缓存上限、中央断重连和 Pod 替换均验证。跨 Host 权限、同名路径、会话和下载不得串线 |
| 维护 | 仅变更 Codex 协议版本时，Pod adapter 负责原生变化，原客户端 `Session` 和 CP 路由无须跟随更改。维护操作在执行端重启前超时，文件核验与 native 结果保留各自结论，超时不补发。用实际代码调用边界和两环境故障注入验证 |

经济性按 `净节省(N) = N × (每 Pod 基线 - 每 Pod 新成本 - 中央每 Host 增量) - 中央固定成本` 报告。当前默认每 worker request 512 MiB，降低进程 PSS 只有在 cgroup 峰值与应用配置允许降低 request 或减缓节点压力时，才会反映到可调度容量。若原地瘦身已达同样目标，继续用原版拓扑。若共享路径只有在禁用用户所需能力时才达标，或必须复制客户端语义到执行端，维持原路径并保留明确的测量结果。参见 [默认资源配置](../../internal/environment/lifecycle.go)。

三个样本的 daemon 和官方 supervisor 合计约 **585 MiB PSS**。若终端、插件、运维和 Agent 成本不变，中央服务、三个 Host 上下文和三个新执行端的合计 PSS 要低于这条进程基线，才有同口径的节省。第二个 Pod 的三个 OMP 进程合计约 793 MiB，需单独考察活跃会话成本。

**构建验证。** 以兼容分支锁定的源码和生产 Node 版本分别构建 standalone、共享入口与执行端；两个新入口从同一源码修订生成。检查执行端入口的生产 import 图和一轮冷启动的已加载模块，确认没有拉入 `bootstrap.ts`、客户端 WS 服务、`AgentManager` 及未启用的 provider/语音/Hub。用干净 Linux 镜像按现有资产挂载真实启动，核对可运行的 Pod 内 Codex、OMP、PTY、`ap-omp` 插件所需依赖。镜像尺寸和模块数量用于定位，功能冒烟与 cgroup/PSS 数据决定实际收益。
