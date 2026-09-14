# ADR 0005: IPC 部署化——stdio/TCP 双传输、单活跃连接与通道健康分层

- **状态**：Accepted（实现随 #87/#88 合入）
- **日期**：2026-09-12
- **决策者**：维护者（2026-09 IPC 部署化设计评审拍板；随 #87 PR 合入后转 Accepted）
- **关联**：Issue #87（传输与握手实现）、#88（连接管理器与恢复出口实现）、ADR 0001（混合架构，本 ADR 细化其传输形态）、ADR 0002（worker 拓扑，并行边界）、`ipc/ipc.schema.json`、`internal/k8s/templates/service.yaml`
- **取代**：无（对 ADR 0001 的细化，不改变其结论）

## 背景

### 问题

ADR 0001 以「控制面本地 spawn TS 子进程（stdio）」描述编排面与会话面的 IPC；ADR 0002 确定部署态 agent-runtime 位于 worker 容器内、复用常驻 app-server。三者随之悬空：

1. 部署态控制面与 worker 内 runtime 之间没有传输形态与鉴权方式；
2. 控制面启动硬依赖本地 node（live 实测：spawn 后等 runtime.ready 超时即退出，VPS 无 node 起不来）；
3. 容器状态机里 failed(runtime_unavailable) 没有恢复出口，且「Pod Ready」「runtime 可用」「会话可交互」三个维度被混在一个状态里。

### 约束与决策驱动

1. **契约纪律**：NDJSON JSON-RPC（`ipc.schema.json`）已冻结「事件只增不删」演进纪律，两侧（`internal/runtime` / `agent-runtime`）已实现——传输更换不应波及帧协议。
2. **密钥红线**：一切凭据值不入代码 / SQLite / 文档 / 日志；轮换 = 集群侧 live patch，零 PR 零重启。
3. **单一写者**：Container.status 只有一个写者（lifecycle），连接组件不得竞争写入。
4. **单控制面副本**：SQLite 单写者决定控制面单副本，worker runtime 无需面向多控制面并发。
5. **集群内信任域**：与网关数据面同姿态，通道不跨不可信网络。

## 考虑的选项

### 选项 A：双传输同构 + 单活跃连接 + per-worker Secret（本决策）

- 方案：stdio（开发态 spawn）与 TCP :4600（部署态控制面主动拨号）跑同一套帧协议与 protocol 层；TS listener 维持单活跃连接；IPC token 为独立 per-worker Secret。
- 优点：开发态零回归；鉴权与轮换语义最小；不引入新协议栈。
- 缺点 / 风险：TS 侧需重写连接层；单活跃策略需要驱逐语义。
- 迁移与回退：配置开关按形态启用；回退 = 切回 stdio（部署态不可用，开发态不受影响）。

### 选项 B：替换协议（gRPC / WebSocket 双向流）

- 方案：为部署态引入二进制 RPC 或 ws 通道。
- 优点：现成的鉴权 / 流控 / 多路复用。
- 缺点 / 风险：帧协议、两侧实现与契约演进纪律全部重写；开发态 stdio 无法共用；在单控制面对单 worker 通道的拓扑下收益不存在。
- 迁移与回退：全量替换，无渐进路径。

### 选项 C：runtime 旁路部署（控制面本地 / 同 Pod spawn）

- 方案：维持「控制面 spawn runtime」形态，回避网络传输。
- 优点：无网络面。
- 缺点 / 风险：与 ADR 0002 的会话数据归属（rollout / 凭证在 worker PVC）直接冲突，已被 ADR 0002 的选项分析排除。
- 迁移与回退：不适用。

## 决策

1. **双传输同构**：NDJSON JSON-RPC 帧协议不变。stdio = 开发态本地 spawn；TCP = 部署态，控制面主动拨号 worker Service :4600（端口随 listener 同变更加入 worker 模板）。配置双向禁则：`stdio ⇔ 无 Kubernetes 配置`、`tcp ⇔ 有`，启动 fail-closed。
2. **握手即注册**：首帧 hello 为兼容性检查（protocolVersion 严格相等，非协商）；hello-ok 即注册完成——TS dispatch 就绪即应答，不叠加二次就绪等待；`runtime.ready` 仅保留 stdio 启动语义。
3. **单活跃连接所有权**：一个 worker runtime 任一时刻至多一个认证连接收发业务帧；新认证成功即驱逐旧连接；**仅认证成功可驱逐**（未认证流量不可扰动在途通道）；驱逐即 fence，不引入 epoch。
4. **IPC token**：独立 per-worker owned Secret（`<cid>-ipc`），先于 Deployment 创建；Provision 重入读回复用（不重生成、不覆盖）；控制面经 API 读 + watch（不入 SQLite、不写本地盘）；轮换 make-before-break——新连接认证成功才驱逐旧连接，承诺为「新旧连接无断档」，**不保护在途 RPC**（非幂等调用失败不得盲目重放，经状态查询对账）；Release 随 owned 语义删除该 Secret。
5. **通道健康分层**：连接管理器只报告通道 snapshot（unregistered / connecting / healthy / reconnecting / unavailable，仅描述 IPC 通道一个维度），**永不写 Container.status**；failed(runtime_unavailable) 的恢复由 lifecycle 在容器锁内经条件 CAS 完成（refs 完整时只重注册），released 不被迟到注册覆盖。
6. **接受的风险**（记录在案）：RBAC 为 namespace 级 `secrets: [get, list, watch, create, update, delete]`（list+watch 成对——client-go watch 断线后 re-list 的惯例要求；update 供 reconcile 孤儿标记打标——#102 live 实证补入；create 无法按 resourceNames 收窄、容器 ID 动态不可预列；控制面本就是该 namespace 的 workload 管理者）；Secret 在 etcd 默认明文（IPC token 为可轮换短周期凭据，轮换即作废；集群静态加密属加固项另行决策）；传输无 TLS（集群内信任域）；token 持有者可驱逐在位连接（单凭据威胁模型）。

## 理由

- 约束 1（契约纪律）与单控制面拓扑共同排除选项 B 的收益空间；约束 2 使 token 必须走集群 Secret + API 读取而非 env 或落盘；单活跃策略由约束 4 顺势推出——多连接广播在单控制面下只增加无 fence 语义的复杂度，而「认证成功即驱逐」以零协议成本同时解决控制面重启后的半开连接与轮换切换两个真实问题。
- 「握手即注册」消除「候选连接验证」与「驱逐旧连接」之间的窗口：hello-ok 本身就是健康证明，驱逐与验证同一时刻发生。
- 权责分离（第 5 条）以结构而非纪律保证：连接管理器没有状态写路径，CAS 条件保证 released 不被覆盖。

## 代价 / 风险

### 正向影响

- 部署态控制面摆脱本地 node 依赖；failed(runtime_unavailable) 获得只重注册的恢复出口；通道健康成为容器详情一等可观察字段。
- 开发态（stdio）行为零变化，既有测试零回归。

### 负向影响与接受的风险

- 见决策第 6 条清单；另：帧上限 1MB 双侧生效（超限断连），Item 尺寸增长时需重评。
- 轮换收敛依赖 kubelet 投影的最终一致性（无固定上界）；watch + make-before-break 保证收敛过程零断档。

### 迁移 / 运营影响

- 控制面部署升级须同步设置 `CONTROL_PLANE_RUNTIME_TRANSPORT=tcp`（否则启动校验拒绝——有意为之）；worker 镜像（supervisord 第三程序）、Secret 卷挂载、RBAC、Recreate 策略由部署收口批次落地。
- 监控需覆盖：通道 snapshot 状态分布、auth_rejected / version_mismatch 错误分类计数。

## 何时重新评估

- 出现多控制面 / 多消费者并发需求（单活跃驱逐语义需让位于 epoch / 多播）；
- 通道需跨集群或经不可信网络（引入 TLS）；
- 单帧 1MB 上限不敷 Item 实际尺寸（按实测调大并双侧同步）；
- IPC 方法集需要双向流式语义（NDJSON 请求-响应模型不敷使用）；
- 集群启用 Secret 静态加密或 Secret 准入策略变化（第 6 条风险清单重评）。

## 证据与关联

- Issue #87 / #88（实现）；#63（S0 spike：断线不中止 turn、resume 恢复附着——恢复行为依据）；#81（worker 模板与 4600 端口拍板）；#83 / #85（供给链与失败恢复基础）
- ADR 0001 / ADR 0002；`ipc/ipc.schema.json`（契约唯一源）；`internal/k8s/templates/service.yaml`（端口预留注释）
