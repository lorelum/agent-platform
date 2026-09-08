# ADR 0002: worker 内 agent-runtime 复用常驻 codex app-server 的部署拓扑

- **状态**：Accepted
- **日期**：2026-09-08
- **决策者**：OutsrYingq（维护者，2026-09-08 设计评审拍板连接形态；S0 spike 通过后确认落地）
- **关联**：Issue #63（S0 spike，验证证据）、ADR 0001（混合架构，本 ADR 细化其部署形态）、`deploy/baseline/supervisord.conf`（worker 进程现状）、`spike/s0-appserver-concurrency/`（harness 与结论）
- **取代**：无（对 ADR 0001 的细化，不改变其结论）

## 背景

### 问题

ADR 0001 确定了混合架构（Go 编排面 + TS 会话面），但 dev 形态是「控制面本地 spawn agent-runtime + runtime 本地 spawn codex app-server（stdio）」。部署形态下三个问题悬而未决：

1. agent-runtime 进程跑在哪里（控制面旁，还是 worker 容器内）；
2. runtime 如何对接 codex 会话（复用 worker 内已有的常驻 app-server，还是自 spawn 专属实例）；
3. 各故障场景（app-server 重启 / runtime 重启 / 连接断开）下，会话与进行中 turn 的恢复责任归谁。

现状事实：每个 worker 容器（supervisord）已运行常驻 codex app-server（`--listen ws://0.0.0.0:4500 --ws-auth capability-token --ws-token-file /run/codex-ws-token`，供电脑端远程接入）与 paseo daemon（自 spawn 一个 stdio codex 实例）；codex 会话 rollout 与凭证落在 worker PVC（`/root/.codex`）。

不定论的后果：runtime 若自 spawn 实例，同一 worker 出现多个会话状态源（端口 / thread / turn 状态不一致风险面扩大）；runtime 若跑在控制面旁，会话数据写进控制面本地盘，违背 PVC 持久化模型；恢复语义不明则 runtime 重启 = 会话流永久丢失。

### 约束与决策驱动

1. **会话数据归属**：codex 会话/凭证必须留在 worker PVC——runtime 必须与数据同处一个容器卷作用域。
2. **单会话状态源**：同一 worker 内会话的内存态（thread/turn）只应有一个权威进程持有。
3. **既有通道不可破坏**：电脑端经 ws:4500 的远程接入与 paseo 通道是现网在用能力，runtime 接入不得要求其变更。
4. **密钥边界**（ADR 0001 / #22）：runtime 零密钥；ws 鉴权 token 已由容器启动脚本从 Secret 写入 `/run/codex-ws-token`。
5. **多客户端并发安全性未经实测**：常驻实例此前只有电脑端一个消费者，runtime 成为第二客户端后的并发行为（事件路由、同 thread 双端、断线、PVC 并发写）需要验证——S0 spike（#63）已完成。

## 考虑的选项

### 选项 A：runtime 在 worker 内，经 ws://localhost:4500 复用常驻 app-server

- 方案：agent-runtime 作为 worker 容器内 supervisord 第三程序常驻；从容器内 localhost 连常驻 app-server 的 ws 监听，Bearer token 读 `/run/codex-ws-token`，与电脑端同路径同 token。
- 优点：不新增 codex 进程；会话内存态单源；runtime 与会话数据同容器；复用既有 token 机制，对现网通道零改动。
- 缺点 / 风险：runtime 与常驻实例耦合（app-server 不可用即会话面不可用）；多客户端并发与 PVC 并发写需验证；协议版本与 worker pin 的 codex 强耦合。
- 迁移与回退：M2 在 worker 镜像与 supervisord 配置中新增第三程序；回退 = 移除该程序，现网通道不受影响。

### 选项 B：runtime 在 worker 内，自 spawn 专属 stdio app-server 实例

- 方案：runtime 按 dev 形态 spawn 自己的 codex app-server（stdio://），不接 4500。
- 优点：runtime 与电脑端完全隔离，互不影响；实现与 dev 形态一致，无需 ws 客户端。
- 缺点 / 风险：同一 worker 出现第三个 codex 进程（常驻 + paseo 的 + runtime 的），PVC 并发写与凭证/锁竞争面扩大；同一会话可能被两个内存态先后持有（电脑端 resume 一个 runtime 创建的 thread 时状态分裂）；`/root/.codex` 的 thread-writer-locks 与 rollout 隔离虽经 S0 观察无冲突，但进程数越多风险面越大。
- 迁移与回退：本选项为 S0 失败时的 fallback；S0 通过后未启用。

### 选项 C：app-server 随 runtime 跑在控制面侧（独立会话面 Deployment）

- 方案：会话面与编排面同宿主部署，runtime 在控制面旁 spawn/连接 app-server。
- 优点：worker 镜像保持轻量。
- 缺点 / 风险：会话与凭证写进控制面本地盘，违背 PVC 持久化与数据归属约束；控制面重建即会话态丢失。
- 迁移与回退：与约束 1 直接冲突，不采纳。

## 决策

采用**选项 A**，并固化以下边界：

1. **一 worker 一个 agent-runtime**：supervisord 第三程序，node 常驻（与 ADR 0001 的「每 worker 一个 TS runtime」一致）。
2. **agent-runtime 位于 worker 容器内**，不在控制面侧 spawn。
3. **复用 worker 内常驻 codex app-server，不自 spawn 第二实例**；当前形态为**一 worker 一 app-server**，多 codex / pi 实例属于后续扩展（见「何时重新评估」）。
4. **连接边界**：runtime 连 `ws://localhost:4500`，鉴权与电脑端一致（`Authorization: Bearer <token>`，token 读 `/run/codex-ws-token`）；initialize 的 `clientInfo.name` 必须使用官方客户端形态名（如 `codex_cli_rs`）——它会成为出站请求的 originator/User-Agent，非官方名会被「仅限官方客户端」类上游门禁拒绝（#63 实测）。
5. **事件消费纪律**：`item/*`、`turn/*` 事件只送达 thread 的附着连接，thread 生命周期与账户类通知广播到所有连接——runtime 必须按 threadId 过滤事件；运行中 thread 收到第二个 `turn/start` 是**注入当前 turn**（不排队不拒绝），因此**平台会话 thread 不得与电脑端共享**，同 thread 互斥由平台层保证。
6. **数据归属**：codex 会话 rollout、凭证、锁全部留在 worker PVC（`/root/.codex`）；per-thread 独立 rollout 文件（#63 实测）；runtime 与控制面不复制会话数据。
7. **恢复责任矩阵**（「证据」列区分：**实测** = #63 harness 直接观察到的行为；**设计预期** = 未在 S0 验证的行为假设，M2 联调故障注入补验）：

| 故障 | 行为 | 证据 | 恢复责任 |
|---|---|---|---|
| app-server 进程崩溃 | supervisord autorestart 拉起；内存态 thread 丢失，PVC rollout 完好 | 设计预期（supervisord autorestart 是配置事实，rollout 持久化在 PVC 是存储模型；**进程重启路径未实测**——S0 未 kill 过 app-server） | supervisord（既有）；客户端经 `thread/resume` 按 threadId 重建（resume 机制本身已实测） |
| runtime 进程崩溃 | 控制面标 failed；服务端只观察到**连接断开**——turn 不中止，事件流等待重附着 | 「连接断开不中止 turn」为实测（#63 S5）；「进程崩溃 ≡ 连接断开」为推断（服务端无法区分二者）；**runtime 自身重启路径未实测** | supervisord 拉起 runtime；runtime 经 `thread/resume` 恢复附着续收（resume/重附着机制已实测）；恢复策略沿用 ADR 0001（标 failed + 提示，自动 resume 为后续优化） |
| runtime↔app-server 连接断开（两端存活） | turn 继续跑 | 实测（#63 S5：turn 运行中 TCP 直毁，另一客户端 resume 后收到该 turn 终态） | runtime 重连 + `thread/resume` 接管事件流 |
| 电脑端与 runtime 并发操作同一 thread | 第二个 `turn/start` 注入运行中 turn（同 turn id，不排队不拒绝） | 实测（#63 S3） | 平台层避免：会话 thread 归属互斥，不与电脑端共享 |

**不在范围内**：控制面 ↔ runtime 的 IPC 传输形态（dev stdio / 部署 TCP :4600，由 `ipc/` 契约与架构设计承载）；LLM 网关部署（独立决策）；一 worker 多 agent server 的实例编排。

## 理由

- 约束 1（数据归属）直接排除选项 C；约束 2（单会话状态源）使选项 B 成为次选。
- S0 spike（#63）消除了选项 A 的核心不确定性：多 ws 客户端并发 thread/turn 互不干扰；事件按「thread 附着连接集合」路由（`turn/start` 不附着、`thread/resume` 附着可双收）；客户端断线不中止服务端 turn，resume 即恢复事件流——resume 恢复附着的机制由此验证，是恢复责任矩阵中「runtime 重启不丢会话」路径的依据（完整重启路径本身未实测，见矩阵证据标注）。
- 并发写方面，ws 常驻实例与 paseo 的 stdio 实例并发 turn 实测无锁冲突、rollout 按 thread 隔离完整（`~/.codex` 自带 thread-writer-locks 与 WAL sqlite）；选项 A 不新增进程数，是风险面最小的选择。
- 代价（协议版本耦合、注入语义需平台自律）有明确对策：worker 镜像钉 codex 版本 + `generate-json-schema` 对照升级；thread 归属互斥由控制面保证。

## 代价 / 风险

### 正向影响

- 会话内存态单源；runtime 重启不丢会话（resume 恢复附着的机制已经 #63 验证；完整重启路径按矩阵证据标注待 M2 补验）；
- worker 镜像只加一个 node 程序，不加 codex 进程；对电脑端/paseo 现网通道零改动；
- 密钥路径复用（`/run/codex-ws-token`），无新增 Secret 面。

### 负向影响与接受的风险

- **注入语义**：app-server 不提供同 thread 并发保护，第二个 turn/start 静默注入——接受，以平台层 thread 归属互斥规避；
- **广播噪声**：生命周期/账户类通知必然到达 runtime 连接——接受，按 threadId 过滤；
- **同容器耦合**：app-server FATAL 期间会话面不可用——接受，依赖 supervisord 重启 + PVC 数据完好（该恢复路径为设计预期，M2 补验）；
- **版本耦合**：协议随 codex 版本漂移（0.144→0.153.4 已发生 `turn/completed` 载荷变更）——接受，钉版本 + schema 对照；
- **验证环境差异**：S0 为本地复刻跑，Linux + k3s PVC 文件锁语义未复验——接受，M2 联调前在 worker 容器内复跑 harness（#63 限制清单）。

### 迁移 / 运营影响

- M2：worker 镜像与 supervisord 增加 agent-runtime 程序（镜像内容变更按部署 SOP bump tag）；deploy/baseline 退役路径不变；
- M2 联调验收必须含故障注入场景，补验恢复矩阵中标注「设计预期」的行：kill app-server（supervisord 拉起后客户端 `thread/resume` 重建会话）、kill runtime（观察服务端 turn 是否继续、runtime 拉起后 resume 恢复附着）、PVC rollout 完整性核对；
- 监控需覆盖：app-server 进程状态、4500 端口可用性、runtime↔app-server 连接状态；
- 回退：移除 supervisord 第三程序即可，现网通道与 PVC 数据不受影响。

## 何时重新评估

- worker 容器内复跑 S0 harness（M2-d 联调前）出现 PVC 锁冲突、rollout 损坏或事件路由与 #63 结论不符；
- codex 版本升级时 `generate-json-schema` 对照发现 ws 鉴权、事件路由或 turn 语义漂移；
- 单 worker 并发会话增长使常驻实例成为瓶颈（可观察：turn 排队时延抬升、app-server RSS 持续增长、客户端连接数接近上限）；
- 出现「一 worker 多 agent server」的真实需求（多 codex 实例、pi 常驻），本 ADR 的「一 worker 一 app-server + 一 runtime」假设被打破；
- codex 官方改变 app-server 多客户端/远控语义（如内建多租户隔离）使本 ADR 的自律机制冗余或失效。

## 证据与关联

- Issue #63（S0 spike：结论、harness、两轮全量跑记录）及 `spike/s0-appserver-concurrency/README.md`
- ADR 0001（混合架构：Go 编排面 + TS 会话面）
- `deploy/baseline/supervisord.conf`（worker 现行进程拓扑与 ws 鉴权配置）
- `agent-runtime/src/codex/appserver.ts`（dev 形态 stdio 客户端，选项 A 的 ws 客户端将参照其 JSON-RPC 封装）
