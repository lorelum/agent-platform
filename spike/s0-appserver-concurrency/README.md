# S0 spike：codex app-server 多客户端并发复用验证（#63）

验证部署态拓扑（ADR 0001）：worker 内 agent-runtime 经 `ws://localhost:4500` 复用常驻 codex
app-server（不自 spawn stdio 实例），与 paseo 自 spawn 的 stdio 实例共存，多客户端并发读写共享的
`~/.codex`。本目录是可复跑 harness 与结论的载体。

## 复跑

```bash
# 先跑断言纯函数的正反向用例（零模型额度，验证「断言在错误数据上会失败」）
node --test spike/s0-appserver-concurrency/assertions.test.mjs

# 再全量跑（真实 turn，约 10 个最小输入）
node spike/s0-appserver-concurrency/run.mjs
# 可调环境变量：SPIKE_PORT（默认 4587）、SPIKE_TURN_TIMEOUT_MS（默认 180000）、SPIKE_RPC_TIMEOUT_MS（默认 60000）
```

前置：

- node ≥ 22（用原生 `http`/`crypto`，零 npm 依赖；WebSocket 为手写最小 RFC 6455 客户端，
  因鉴权要求在升级请求头带 `Authorization: Bearer`，浏览器形态 API 做不到）
- `~/.codex/config.toml` 已配置可用模型（真实 turn，全程约 10 个最小输入）
- npx 可拉取 `@openai/codex@0.153.4`（与 worker 镜像 pin 同版，首次后走缓存）

输出：stdout 每场景 PASS/FAIL + 观察记录；完整 JSON 明细（全量通知时间线、resident 日志）写入
临时目录 `codex-s0-*`（路径随报告打印，不落仓库）。六场景全 PASS 退出码 0。

**PASS 语义 = 断言级**：场景回调对关键预期（路由隔离、注入语义、rollout 完整性、断线续跑、
鉴权拒绝码）做硬断言，不满足即 FAIL——不是「脚本执行完成」。断言纯函数集中在
`assertions.mjs`（广播白名单等），未知广播方法会被判泄漏而 FAIL（fail-closed），人工归类后
更新白名单。终态等待按 **turn id 归属**、历史事件按**单调 seq** 隔离（wall-clock 同毫秒
截断会放行历史事件、无 turn id 会被同 thread 前序 turn 的完成事件冒名——两者均为复跑实测
踩过的坑，回归用例见 `assertions.test.mjs`）。断言中依赖模型"回显标记"的只作为观察项（note），
协议语义全部用确定性证据（事件路由、turn id、userMessage item 记录）断言。

## 拓扑复刻（对应 deploy/baseline/supervisord.conf）

| spike 组件 | worker 对应物 |
| --- | --- |
| 常驻实例 `--listen ws://127.0.0.1:PORT --ws-auth capability-token --ws-token-file <运行时随机>` | `codex-app-server` program（0.0.0.0:4500 + Secret 注入 token；本地仅绑址不同，鉴权路径一致） |
| 独立 stdio 实例 | paseo daemon 自 spawn 的 codex stdio 实例 |
| ws 客户端 A/B/C | 电脑端远程接入 / agent-runtime（规划）/ 新接入方 |

## 结论

**总体：可行。常驻 ws 实例可安全服务多个并发客户端，无需启用"runtime 自 spawn stdio 实例"备选。**

### 分场景

| 场景 | 结论 |
| --- | --- |
| S1 异 thread 并行 | 两 ws 客户端并发 thread/start + turn/start：turn 并行不阻塞、回复不串（各自只收到自己的标记） |
| S2 事件路由 | turn 级事件（item/\*、turn/\*）不发无关连接；thread 生命周期与账户类通知广播到所有连接（清单见下）——消费方必须按 threadId 过滤 |
| S3 同 thread 双端 | idle 时：B 的 turn/start 被接受但事件只到 A（thread 创建者），B 零事件；**运行中：B 的 turn/start 返回与运行中相同的 turn id，输入作为 userMessage 注入当前 turn（不排队、不拒绝）**——注意：注入的 userMessage 在模型**当前回答完成后**才被应用进 turn（RPC 本身立即返回同 turn id）；thread/resume 把调用连接加入附着集合，此后事件双收 |
| S4 共享目录并发写 | ws 实例与 stdio 实例 turn 同时进行：每 thread 独立 rollout 文件、JSONL 全部可解析、无锁冲突迹象（`~/.codex` 自带 `thread-writer-locks/` 与 WAL sqlite） |
| S5 客户端断线 | A 崩溃（TCP 直毁）**不中止服务端 turn**、不影响其他客户端；别的客户端经 thread/resume 接管该 thread 的事件流（含进行中 turn 的完成通知）；常驻实例保持健康（新连接 initialize + /readyz 200） |
| S6 鉴权握手 | 无 token / 错 token → WebSocket 升级层 HTTP 401；正确 token 经 Bearer 头通过；token 文件机制与 worker 现状一致 |

### 事件路由模型（runtime 事件流的设计依据）

每个 thread 维护**附着连接集合**：

- `thread/start`：创建者自动附着
- `thread/resume`：加入附着集合（可与原附着者并存、双收）
- `turn/start`：**不改变附着**——未附着的发起方收不到任何事件
- `item/*`、`turn/*` → 该 thread 的全部附着连接
- 广播到所有连接（与 thread 无关也送达）：`thread/started`、`thread/status/changed`、
  `thread/goal/cleared`、`account/rateLimits/updated`、`remoteControl/status/changed`、
  `mcpServer/startupStatus/updated`、`warning`、`deprecationNotice`

### 横切发现

1. **`clientInfo.name` 不是展示字段**：initialize 的 clientInfo.name 会被设为出站 originator 并拼进
   User-Agent。自建中转站若有"仅限官方客户端"门禁，非官方名会 403 且每请求重试 5 次后才失败
   （一次 turn 约 13s）。runtime 接入必须用官方形态名（`codex_cli_rs`），或网关侧豁免。
2. **协议漂移**：0.144 → 0.153.4，`turn/completed` 载荷从 `{usage}` 变为 `{threadId, turn:{status,…}}`
   （`agent-runtime/src/codex/session.ts` 仍按旧形状读）。客户端必须锁 worker pin 版本；升级时用
   `codex app-server generate-json-schema` 重出 schema 对照。
3. 每连接必须独立 initialize（未初始化连接的方法调用被拒"Not initialized"；同连接二次 initialize
   报"Already initialized"）。
4. **同 thread 并发保护不由 app-server 提供**：运行中的第二个 turn/start 是静默注入。平台层要自己
   保证会话 thread 归属互斥（runtime 会话不与电脑端共享 thread）。

### 限制与需集群内复验项

- 本地 Windows 复刻跑（同版本 codex 二进制）；Linux + k3s PVC 文件锁语义未复验——建议 M2-d 联调前
  在 worker 容器内跑一次本 harness（worker 镜像含 node，脚本可直接运行）。
- **app-server / runtime 进程重启恢复路径未实测**：S5 实测的是「客户端 TCP 连接直毁」，
  未 kill 过 app-server 或 runtime 进程。ADR 0002 恢复矩阵对这两行标注「设计预期」，
  M2 联调故障注入补验（kill app-server / kill runtime 后 resume 重建）。
- 只验证低并发正确性（≤ 3 客户端、约 10 turn）；未做长稳/压测。
- 未跑 paseo daemon 本体（只复刻"独立 stdio codex 实例并跑 turn"形态；paseo 自身状态在
  `/root/.paseo`，与 `~/.codex` 不重叠）。

### 对 runtime 接入（后续实现 issue）的直接影响

1. runtime 用专用连接 + initialize（clientInfo.name 用官方形态名）
2. runtime 经 thread/start 创建的会话：自己是附着者，事件直达；**runtime 重启后按 threadId
   thread/resume 即恢复附着续收事件**（S5 验证的会话恢复基石）
3. 事件流必须按 threadId 过滤（广播类通知必然到达 runtime 连接）
4. 平台会话 thread 不与电脑端共享（注入语义 + 事件按附着而非按发起方路由）
5. ws token 从容器内 `/run/codex-ws-token` 读取（与电脑端同路径同 token）
