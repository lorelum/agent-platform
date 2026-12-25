# ADR 0033: 领域边界、装配所有权与薄控制面协调

- **状态**：Accepted

## 背景与约束

创建一个环境会同时涉及资源、固定程序组合、原生配置、Skills、指令、MCP、Plugin 与外部连接。若这些规则都归生命周期服务，新增装配能力会不断扩大该服务；若全部类型由 SQLite 层定义，领域政策又会随持久化实现组织。

目标是让事实所有者拥有模型和规则，而不是通过拆服务获得目录整齐。保留一个 Go module、一个 CP SQLite、真实 npm/镜像/进程边界，以及既有资源锁、事务、安全与恢复语义。原生客户端和外部静态 GitOps 清单的所有权不进入 CP。

## 替代方案与取舍

- **生命周期服务 + 全局 storage 模型中心**：短期接线少，但装配政策和业务模型仍由生命周期与持久化实现牵引。
- **只重命名目录**：不改变依赖和规则归属，无法阻止同类问题继续累积。
- **拆服务、拆库或通用 Apply/Manager**：增加外部一致性或统一模型成本，没有当前独立运行需求支撑。
- **模块化单体 + 薄跨域用例**：采用。保留同进程原子受理和锁，将技术与原生知识隔离到明确边界。

## 职责

保留一个 Go module、一个 CP SQLite 和实际 npm/镜像/进程边界；不因分包拆服务、拆库或建立第二套锁/恢复体系。

| 所有者 | 当前责任 | 独立决策记录 |
|---|---|---|
| `controlplane/accounts` | 平台本地账号、密码校验、凭据有效性及撤销、唯一管理员初始化和显式恢复；多用户资源归属与实例公共资源库规则 | [ADR 0034](./0034-local-accounts-and-resource-ownership.md) |
| `controlplane/environment` | 常驻生命周期、固定组合、算力、角色资源引用、稳定身份与恢复；唯一资源 reconciler | [ADR 0006](./0006-container-lifecycle-state-machine.md)、[ADR 0029](./0029-multi-agent-resident-environment.md) |
| `controlplane/assembly/agentconfig` | Codex 来源、OMP 原生模板/实例快照及应用政策 | [ADR 0030](./0030-targeted-codex-catalog-reload.md)、[ADR 0031](./0031-omp-native-config-snapshots.md) |
| `controlplane/assembly/skills` | 当前内容/模板、固定输入、覆盖和清理责任、回执 | [ADR 0032](./0032-skills-explicit-injection.md) |
| `controlplane/assembly/instructions` | 命名文本、覆盖/清除与应用事实 | — |
| `controlplane/assembly/connections` | GitHub 稳定账号/OAuth 与 Lark 稳定 appId 命名配置、共享引用/删除政策；Lark 受限原生操作的公开输入与 Secret 保存事实，不拥有用户 token | [ADR 0035](./0035-external-connections-github-and-lark.md) |
| `controlplane/assembly/mcp` | 统一 stdio/HTTP 来源、Secret 敏感输入、精确接受快照/名字范围、显式应用、阶段结果与脱敏只读回读 | [ADR 0037](./0037-mcp-and-native-plugin-governance.md) |
| `controlplane/assembly/plugins` | 原生 marketplace 清单发现、Plugin 显式应用/启停/更新及 Hook 审阅信任分离 | [ADR 0037](./0037-mcp-and-native-plugin-governance.md) |
| `controlplane/execution` | 临时任务环境准入、生命周期、Pod 签名协议与运行/收集/交付 | [ADR 0020](./0020-pi-ephemeral-execution.md) |
| `controlplane/sandbox` / `ap-sandbox-daemon` | 独立临时隔离沙箱域：Caller 归属与隔离、固定模板快照、三类操作键占位与只读查回、有界队列/预算与单写者回收、实例级 mTLS 与 Pod UID 校验、单活动互斥与原子空闲封锁、在线流式文件与串行 Exec（Proposed，替代旧 `execution`；并存期保留 ADR 0020） | [ADR 0038](./0038-ephemeral-sandbox-domain.md) |
| `controlplane/agentrun` | 账号私有的 OMP 定义版本、一次性 C/R 受理、派发与汇报。SQLite 保存所用 revision 和目标 Pod，Worker 监管独立进程并保存 SDK 历史 | [ADR 0018](./0018-retire-cp-sessions.md#ap-自定义-omp-run) |
| `controlplane/usecase` | 创建输入的原子受理、显式整组更新、首次装配及账号启停与 worker 的薄协调；GitHub 创建必选且固定，Lark 创建可选、运行中可显式注入 | 本文 |
| `gateway` | 独立三协议服务、管理写与逐请求执行授权 | [ADR 0003](./0003-llm-gateway-v2.md)、[ADR 0021](./0021-gateway-protocol-groups-execution-auth.md) |
| `workerbridge` / `workercontract` | Linux Worker 进程桥、mTLS 身份验证、原生进程与工作区/终端边界、独立 Run 监管，以及 CP 与 Worker 共享的路由、自定义运行时清单和 MCP 投影定义（CP 不依赖服务端实现） | [ADR 0036](./0036-worker-bridge-mtls-and-terminal.md) |

规则归领域，`internal/controlplane/usecase` 只组织用例；reconciler 调用同一入口，不另建装配控制器或通用 Apply/Manager。`environment` 消费准备后的配置，不解释模板、skills 或账号政策。

领域定义模型、不变量和所需窄端口；`controlplane/adapters/sqlite` 实现持久化、既有迁移与跨域原子事务。环境、固定组合、首次输入、幂等和引用守卫在同一 DB 事务受理；保留环境/创建互斥的范围和顺序。Secret/DB 非分布式事务，只有未受理资源才允许失败清理，不能补偿删除已接受资源。

`controlplane/native/{codex,omp,pi,paseo}` 只拥有原生格式、路径、参数、provider 和加载语义，不依赖 HTTP、SQLite、client-go 或完整环境对象。`controlplane/adapters/{httpapi,sqlite,kubernetes,workerops,runworker,github,gatewayclient,registry}` 处理外部技术。Kubernetes 只解释资源与准备后的投影（且 `internal/controlplane/adapters/kubernetes` 是仓库唯一允许直接导入 `k8s.io/*` 的目录树），OCI 组合准入规则仍归 execution。CP 通过管理 API 访问网关，不导入网关内核。`internal/controlplane/` 下按职责归组上述控制面领域、协调层、适配器、启动配置与共享基础支持包。

`web` 按 `environments`/`assembly`/`custom-agents`/`executions`/`gateway`/`runtime-assets` 组织实际业务，共享 UI/API 基础设施仅保留真实复用。契约源见 [架构地图](../architecture/README.md#运行资产前端与契约)。`workers/resident` 拥有公共启动、工具和 supervisor，`agents/<agent>/<mode>` 只交付专属资产。

`internal/workerbridge/runhost` 执行并监管已接受的 Run。`agents/omp/resident/runner` 从固定只读 OMP 资产挂载启动 SDK。`agentrun` 的后台派发处理自己的 C/R 记录，与环境和装配 reconciler 独立。

## 依赖与受理不变量

- 领域之间通过明确输入和消费端所需窄端口协作，不互相导入应用服务；进程入口构造实际依赖，不能把规则搬进 wiring。
- 创建与首次装配仍在同一 SQLite 事务中固定环境、组合、输入、幂等及引用；不能为了分包拆开事务，也不建立通用仓储框架。
- 环境操作锁和创建受理互斥继续覆盖原有竞争范围，资源就绪回调复用相同应用入口；不得另建装配 reconciler、锁表、队列或后台恢复循环。
- 原生模块接必要值而非完整环境/存储对象；Kubernetes adapter 只接准备后的内容和资源要求。OCI 元数据读取与任务组合准入不是同一个所有者。
- 保存、受理、文件到位、原生 Reload 与采用是独立事实。不能以一个通用成功布尔值抹平各能力的错误、清理责任和未知状态。

## 理由与边界

按变化原因和事实所有者划分，保留单进程事务和明确互斥，避免以通用配置对象抹平来源与效果。新增独立信任边界、新运行拓扑或新核心能力域时，应单独建立 ADR 并在上表挂链，不再把详细规则堆入本总纲。

普通恢复不读取最新 Skills/指令/MCP 模板，OMP 使用已接受实例快照，GitHub 使用原共享连接的当前 OAuth Secret。当前源码落点归 `docs/architecture`，操作步骤归 `docs/operations`。

## 后果与重新评估条件

窄端口不能消除跨域事务和效果顺序，目录分层也不能代替恢复验证。装配、资源与原生效果仍在同一用户操作中发生，维护者需要保留事务受理、资源身份、回执和实际运行证据，而非只以编译通过判断边界成立。

真实跨域用例无法保持现有一致性、原生契约出现新的持久化需求，或出现独立运行/安全隔离要求时重新评估。新增一种装配能力或 agent 本身不构成拆服务、统一配置引擎或动态注册的理由。
