# ADR 0038: 临时隔离沙箱域（AP Sandbox）的信任、协议与交付边界

- **状态**：Proposed
- **关联范围**：`internal/controlplane/sandbox/`、`cmd/ap-sandbox-daemon/`、`internal/controlplane/adapters/{httpapi,sqlite,kubernetes}/`、`contracts/sandbox/`

## 决策摘要

AP Sandbox 为每个临时工作区分配一个 Pod。非 root 守护进程 `ap-sandbox-daemon` 通过实例级 mTLS 接收控制面请求，同一时刻只执行一个前台命令。控制面负责 Caller 归属、模板快照、配额、操作键和回收；Kubernetes 提供 Pod UID、当前 IP 与容器终止事实。文件与日志仅在线交付，控制面不保留文件和原始 `stdin`，不使用 `pods/exec`。

## 背景与关键约束

同一工作区可以运行多轮命令并导出指定文件。调用方只能经控制面访问现场，断线恢复必须找回原操作，不能重复派发。

1. **受控内网自托管定位与证据诚实**：自托管仅服务形态，不提供公共托管，以 CP HTTP 作为唯一外部编程入口，明确不负责客户端 CLI / SDK / Skill 或上层业务编排；面向受控研发/评测团队认可的镜像与脚本，单容器同 UID 现场自报事实不能替代独立防篡改审计或外部 Verifier 判分。
2. **无循环依赖的实例身份绑定**：Pod UID 与 IP 在建 Pod 后产生，预签证书不能依赖它们；CP 重启后必须依据持久受控信任根并重新核对 K8s 当前 Pod UID 与 IP，无损接回原现场、拒绝错连。
3. **无网独立运行与最小权限网络扩展**：`network=none` 默认不依赖模型网关或公网策略，且与常驻 Worker 的命名空间、凭据根和 K8s 限流配额完全隔离。模型网关（`gateway-only`）与受控公网出站（`internet` / `internet-gateway`）均默认关闭并采用独立部署开关与 Caller 权限，互不隐式联动，也不改动常驻 Worker。
4. **不可重放与断线找回**：CP 不存文件字节、原始 `stdin` 与敏感 `env`，调用方须凭客户端预留键做只读 GET 找回，严禁把未命中、过期或未知当作自动重放许可。
5. **非特权与可靠回收**：Pod 满足 PSA `restricted`，设置 `restartPolicy: Never`。空闲回收不得中断在途上传；确认原 UID 的 Pod 消失后再删除 Secret 并释放算力。

## 架构方案与职责边界

```text
经授权的外部 HTTP 调用方（评测程序 / 自动化服务 / 外部系统）
  │  专用 Caller Bearer（CP HTTP 为唯一外部编程入口；独立于管理 Token / 用户 Cookie）
  ▼
CP HTTP + controlplane/sandbox（SQLite 追加迁移 + 独立 K8s 创建/清理限流）
  │  独立 Sandbox 信任根 mTLS :4701（预签 sandboxId 实例证书 + 每次重连核对 K8s UID/IP + 协议版本）
  ▼
独立执行命名空间 Pod（PSA restricted / restartPolicy: Never / fsGroup 非 root PID 1）
  └─ ap-sandbox-daemon（/opt/ap 只读，/run/ap-tls 0440 只读，/run/ap-daemon 日志，/work 单卷含 .staging）
```

| 组件 / 所有者 | 负责（真源与规则） | 明确不负责（非目标边界） |
| --- | --- | --- |
| `controlplane/sandbox` | CP HTTP 作为唯一外部编程入口；Caller 归属隔离、固定模板与资源档快照、四模式网络权限校验、三类键占位/指纹、有界队列与预算、单写者生命周期、后台未知收敛与回收 | 公共托管、客户端 CLI / SDK / Skill、保存文件字节或原始 `stdin`/敏感 `env`、解析 Agent 格式、判分或业务编排、内置集群 CIDR/防火墙/代理或通用工具安装器 |
| `controlplane/adapters/kubernetes`（Sandbox 适配器） | 独立 Sandbox 证书签发与受控 Secret 读取、执行域 Pod/Secret 渲染（单一定型 daemon 布局、`fsGroup` 与 `app.kubernetes.io/name=ap-sandbox` + `ap.sandbox/network=<模式>` 标签契约）、按稳定名核对现存 UID/IP、按 UID 前置条件删除、独立限流 | 决定业务配额或重试策略、复用 Worker Bridge CA/限流器、授予 `pods/exec`、替部署者下发公网出站或 DNS 放行规则 |
| Kubernetes / kubelet | Pod 调度、UID 与 IP 分配、容器退出码/`OOMKilled`/`activeDeadlineSeconds` 兜底 | 证明业务语义通过或无残余工作区脏数据 |
| `cmd/ap-sandbox-daemon` | Linux 静态 Go PID 1、实例 mTLS 与 Downward API UID/版本核验、内存单活动锁与原子空闲封锁、同卷原子上传、带完成清单的稳定导出、串行 Exec 与进程组清场、本地绝对截止与有界日志 | 跨实例鉴权、跨 Exec 保留后台进程、防篡改审计 |
| 经授权的外部 HTTP 调用方（评测程序 / 外部 Verifier / 业务系统） | 请求前落键、核验导出归档与完成清单并本地原子落盘后显式 `DELETE`、候选树还原、独立判分与上层业务编排 | 直连 Pod IP、绕过 CP 维护服务端状态 |

## 关键架构取舍

| 决策点 | 选定方案与理由 | 已否决/延后替代及接受代价 |
| --- | --- | --- |
| **运行域与 Pod 拓扑** | 每个 Sandbox 使用独立 Pod，单容器内由非 root PID 1 管理进程，`restartPolicy: Never`。无需放宽常驻 Worker 的挂载和进程权限 | 每个现场有独立冷启动开销。命令和 daemon 共享 UID，`source=sandbox` 不等同于独立验证 |
| **控制通道** | 维护独立版本化静态 Go `ap-sandbox-daemon`（`:4701`）。提供稳定的 `execId` 去重与缺失围栏、单活动互斥、原子空闲封锁、字节偏移分流日志和同卷原子发布 | 否决 K8s 原生 `pods/exec`（缺少上述状态机与流式文件边界且放大 CP RBAC 权限）。接受增加一个静态镜像与协议版本面 |
| **交付模型** | 纯在线现场交付：`exec` 结束不销毁沙箱，调用方按确定 ID 拉取日志与带完成清单的导出归档，本地校验落盘后显式 `DELETE`；Pod 回收后 `emptyDir` 消失，CP 仅留元数据 | 相对旧 24h 产物留存，省去 CP 产物卷记账、整包收集脆弱性与对象存储依赖；代价是调用方须在截止前落盘，超期不自动重跑 |
| **实例信任与恢复** | 独立于 [ADR 0036](./0036-worker-bridge-mtls-and-terminal.md) 的双 CA 信任根。建 Pod 前按不可复用 `sandboxId` 签发实例服务端叶证书（SPIFFE URI + 合成 SNI，不预设 IP/UID），Pod 以 `fsGroup` + `0440` 只读挂载；CP 每次重连/重启从 K8s 重新核对原 Pod UID 与当前 IP，daemon 用 Downward API 校验自身 UID | 消除 Pod UID/IP 循环依赖并支持 CP 无损重启接回；代价是每沙箱管理短期实例 Secret，且诚实界定同 UID 负载可读挂载凭据（握手证实例绑定与防错连，非硬件远程证明） |
| **操作键、受理与互斥** | `create` 走持久队列（`queued`），`exec` 同步受理不建持久队列；三类键支持只读 GET 找回。因单容器 PID 1 + `restartPolicy: Never`，daemon 用短互斥锁维护纯内存状态机、去重表与原子条件空闲封锁（不跨 I/O 持锁），消除空闲定时器误杀在途大上传 | 接受 CP 崩溃时未确认的派发须进入有界写封锁并在原 UID 上后台收敛（超时则回收现场），换取不持久化敏感输入与绝不双启重放 |
| **网络模式与公网出站边界** | 保持单一 `network` 四枚举（`none`、`gateway-only`、`internet`、`internet-gateway`），由独立部署开关（`CONTROL_PLANE_SANDBOX_INTERNET_ENABLED` 与 `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP`）和独立 Caller 权限（`allowInternet` 与 `gateway`）组合授权。AP 仅决定权限、Pod 标签（`app.kubernetes.io/name=ap-sandbox` + `ap.sandbox/network=<最终模式>`）、daemon 能力配对与受限 `:8082` 模型入口；实际公网出站、受控 DNS 及节点/内网/回流隔离完全交由部署者外部清单与集群运维，先实测验证再启用 | 否决拆出独立 `gateway` 布尔字段或将 CIDR/代理/工具安装器写进 CP（避免创建指纹漂移与平台耦合集群拓扑）。接受启用公网后工作区代码、配置和临时凭据可能外传，两种联网模式均不替代严格离线评测 |

## 不变量、安全与恢复边界

- **信任与存在性隐藏**：
  - 专用 Sandbox Caller Bearer 独立于管理 Token 和用户 Cookie；`callerId` 仅由服务端凭据映射决定，轮换密钥不改变归属与幂等域。
  - Caller 策略、Key 摘要以及固定模板和唯一 daemon digest 均由 CP SQLite 持有，管理员写入按 revision 做乐观并发控制。以每次授权或新受理直接读库的成本，换取提交即生效、无缓存失效窗口；准入和出队在短写事务内读取，外部调用不占事务。读取失败不放行也不伪装为空列表，也不推断为撤权。更新或停用模板、更换统一 daemon 只影响新受理，不修改排队、运行中及历史实例快照。部署上限仍独立生效。
  - 首次启用整批导入旧配置，空导入也记录完成；不持续同步 Secret，以免重启复活旧 Key。历史缺配、禁用或无 Key 都不释放归属。签发明文只交付一次，恢复备份须先排除旧授权复活。
  - 任意带 `sandboxId` 或三类键的端点先校验归属：跨 Caller、不存在与已过期清理返回完全相同的 `404` 结构，不泄露他人资源存在性；列表先按 `callerId` 过滤再分页；`403` 仅用于不泄露他人资源存在性的能力/策略拒绝。
  - 上游模型 Key、CP 管理密钥、Caller API Key、CP 客户端私钥、用户外部凭据与 K8s SA Token 均不进沙箱；普通 `env` 禁覆盖 `AP_*`。模型网关与公网出站均默认关闭，新请求按「公网部署开关（`422 SANDBOX_INTERNET_CAPABILITY_DISABLED`）→ 模型部署能力（`422 SANDBOX_MODEL_CAPABILITY_DISABLED`）→ Caller 权限（`403 SANDBOX_CAPABILITY_FORBIDDEN`）」校验，网关运行时不可达（`503`）语义分离，均不静默降级；模板 `defaultNetwork` 不授予权限，但部署关闭时仍允许启动、恢复及接受显式降级。
  - **公网模式信任边界**：`internet` 不依赖网关部署且绝不获发模型令牌或 `HostAliases`，仅 `gateway-only` 与 `internet-gateway` 允许登记网关授权、连接执行入口 `:8082` 并按轮 `injectGateway=true` 注入凭据。AP 仓库基线保持默认双向拒绝，不自带公网或 DNS 放行规则，不新增 Sandbox 用户 Ingress、NodePort 或宿主端口；部署者须在目标集群实测证明 Pod/Service CIDR、其他现场、K8s API、本机节点、局域网、VPN、元数据、未防护地址族及公网回流均被隔离后方可启用公网，不能仅凭 RFC1918 排除表或静态渲染声明安全。允许公网出站意味着代码、配置与在途临时凭据均可外传，单容器同 UID 不是凭据隔离边界，安装阶段不主动注入模型令牌，且联网模式不替代严格离线评测。
  - **撤权与恢复边界**：排队与 `provisioning` 均复核当前部署开关与 Caller 权限（含建 Pod 前及标 `ready` 前；已尝试建 Pod 时须先保留原 Pod UID、OOM 及早于截止的 kubelet 终态事实，再拒绝失权现场进入 `ready` 并转清理）；已运行 `ready` 现场不承诺在线切网，也不因部署能力关闭误阻塞日志读取、导出或删除，立即收回网络须显式 `DELETE`。旧版省略 `network`/`gatewayInjectionSupported` 的 daemon 仅兼容 `none`，其余三种模式必须与 `/v1/ready` 精确配对。
  - Pod 通过 `fsGroup` 与 `0440` 保障非 root daemon 启动可读 `/run/ap-tls/` 且可写 `/work`、`/run/ap-daemon`；文件 API 严禁访问 `/opt/ap`、`/run/ap-tls`、`/run/ap-daemon`、`/work/.staging`、`$HOME`、`/proc` 与容器根。
- **一致性、并发与归因**：
  - 同一 Sandbox 单写者串行推进外部创建与补偿；建 Secret/Pod 前落持久意图，返回后复核停止意图，迟到成功直接按 UID 回收，绝不发布 `ready`。
  - 终结归因遵循确定优先级：已持久化的 CP 停止意图永不覆盖；否则优先取 kubelet 终止事实（`OOMKilled` > daemon 本地截止退出码 `124` / K8s `DeadlineExceeded` / `FinishedAt >= deadlineAt` > 其他异常退出 `pod_lost`），绝不以 CP 恢复时刻的墙钟 `now >= deadlineAt` 覆盖先前的 OOM 或崩溃。
  - 空闲回收仅在收到 daemon 原子封锁成功回执后推进；`idle_fenced` 保持可查询直至显式停止或绝对截止，禁止用无条件 `stop` 绕开空闲封锁检查；显式 `DELETE` 永不被写封锁或未知操作阻塞。
  - daemon 失联不等于现场丢失，仅在 K8s 确认原 Pod 终止/消失后才标 `pod_lost`/`lost`；Exec 派发状态不明且 daemon 无记录时，CP 写封锁并由后台独立收敛，仅在 daemon 原子 `fence-absent` 确认后方可标 `not_started`（启动前明确拒绝如 `cwd` 缺失可直接标 `not_started`），绝不在替身 Pod 重放。
- **保留与版本边界**：
  - 活动资源及任何未清理义务永不过期；终态且外部清理确认后元数据与三类键保留 24 小时，物理清理后 GET 返回 `404`（无永久墓碑），客户端绝不得把未命中、过期或未知当作自动重放依据。
  - CP 与 daemon 显式校验协议主版本（`v1`），不兼容直接拒绝；破坏性升级采用双版本兼容或先停受理排空；SQLite 仅追加迁移，不对运行库 `goose down`。

## 代价、局限与重新评估条件

- **已接受代价**：每沙箱独立 Pod 与短期实例 Secret 带来冷启与 API 开销；`emptyDir` 共享节点临时盘预算，盘压或 OOM 会令未拉取的在线日志/文件丢失；单容器同 UID 仅适合受控内网负载；跨 Exec 不保留后台守护进程，清场失败直接回收沙箱。
- **重新评估条件**：承接不可信第三方多租户代码或需要集群内防篡改收集/判分；实测高并发批跑中 Pod 冷启或高频大数据集传输成为主要瓶颈；或需要跨轮保留受管后台守护进程时重新评估。

## 关联真源

- [AP Sandbox 部署与接入指南](../operations/sandbox.md)
- 契约：[公开 HTTP API](../../contracts/http/control-plane.yaml)、[CP ↔ daemon 协议 v1](../../contracts/sandbox/daemon/v1/protocol.md)、[跨端点语义与示例](../../contracts/sandbox/README.md)
- 关联 ADR：[ADR 0033（领域边界总纲）](./0033-domain-ownership-and-controlplane.md)、[ADR 0036（Worker Bridge mTLS 范式对照）](./0036-worker-bridge-mtls-and-terminal.md)
