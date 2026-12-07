# #477 官方 Desktop 配对验收

AP 基线 `be343d465b27`，Paseo fork 基线 `05b92c5f0a25`。结果来自两个工作树的本地候选。验收使用同一个官方 Windows Desktop 0.19.2 窗口、候选 Central、AP 与隔离 Worker。Host/Pod 定位使用夹具。验收的操作与私网协议见[双仓合同](../../contracts/agent-run/v1/paseo.md)。

| 复跑场景 | 观测 |
| --- | --- |
| 在 Host A 草稿的「配置文件」选择预制定义并发送 | Central 创建回执完成，C `588ba8e5…` 对应 R `0e69e082…`，实际 revision 2，`succeeded`。仅选择模型时草稿缺少 `definitionId`。 |
| 通过 API 创建两条输入不同的会话，在同一窗口开启「显示后台工作区」 | Host A 的后台工作区由 0 行变为 1 行。其中两个标签分别显示 `API1`、`API2` 标记。只选 Host B 时列表为 0，切回全部 Host 后恢复为 1。修复后沿用原有会话和工作区 ID。 |
| 活动时从输入框补充要求 | R `bd473d10…` 的历史出现一条匹配的用户消息，模型按补充要求回答，Run 成功。 |
| 用「停止 Agent」取消活动轮 | R `ebe6dec0…` 确认 `cancelled`。 |
| 同一 C 上结束 R1 后普通追问，向旧 R 投递操作，使用 B 读取 A 的 C | 真实 Worker 上 R2 恢复 R1 上下文，过期 R1 操作返回 `409`，跨 Host 查询返回 `404`。 |
| 在同一标签续聊后重启 Central | 重连恢复两轮历史和原 C。 |
| Central 已选 R1，延迟交付引导和停止，分别等 R2 在运行时放行 | AP 对两个旧操作均返回 `409`，两个 R2 均执行成功。迟到引导场景由夹具结束 R1 来控制放行时间。 |

修复前，开启「显示后台工作区」后列表为空。修复将隐藏属性留在共享 workspace 上。重新登记后，窗口通过原有标签进入两个会话。Windows 验收环境缺少 `paseo://` 系统关联，操作系统直接唤起深链仍待验证。真实工具审批随 #479 联验。

AP 定向验证 `TestAgentConversationPlacementReplayAndFixedSnapshot` 和 `TestPaseoAgentConversationRoutesScopeToCurrentWorker` 覆盖固定上界分页和 Host 授权。fork 的 0.18.2 无窗口客户端验证首条幂等、历史分页、增量及定向重试。单窗口证据文件包括 `background-ui-fixed.jsonl`、`active-ui-steer.jsonl` 和 `active-ui-cancel.jsonl`。

## #484 合并前回归

- SQLite 夹具先保存 R1 的终态，再让同一 C 的 R2 在绑定前失败。快照仍显示 R2，原回执可查询。派发器只发出一次启动请求，目标是新建的 R3，且 `previousRunId` 指向 R1。此处验证 AP 的历史选择和派发。实际 OMP SDK 的续聊证据见上表。
- 隔离 Docker 夹具使用当前 AP 派发器、Worker bridge 和锁定的 OMP SDK。对话 `e4730a7e…` 的 R1 保存测试事实，R2 注入目标 Pod 替换错误并在绑定前失败。R3 `81f5ac4f…` 的模型请求包含 R1 的输入，汇报返回同一事实。Worker 只收到 R1 和 R3 的两次启动请求，本地模型端点记录的 9 个请求均未包含 R2 输入。
- 两个空闲标签各轮询 10 次。Go 测试通过实际 client-go 向本地 HTTP 夹具发请求，完整探测路径计数为 100 次 Kubernetes 请求和 20 次 Worker `HEAD`，改动后为 60 次和 0 次。两个首屏快照另计 6 次 Kubernetes 请求。每个历史请求检查凭据、已发布目标和当前 Pod。夹具覆盖目标撤回、Pod 替换和账号禁用。
- 配套 fork 以 Central 最近一次成功发往当前连接的 Run 状态选择首次操作目标。已知空闲时可创建新轮，已知活动时固定该轮，缺少该连接的下行记录时拒绝。原版 Desktop 的渲染和点击时可见状态未纳入观测。上表记录的是此前的 Desktop 配对结果。
- 容量回归在隔离 Docker 容器中使用 AP 派发器、实际 Worker bridge 和锁定的 OMP SDK。对话 `4e31a832…` 的 R1 `d368b40b…` 成功后，八个其他 Run 占满 Worker。R2 `8067a433…` 已绑定 revision 1，收到带 `X-AP-Run-Unclaimed: 1` 的实际 `429`。其 Worker 查询返回 `404`，磁盘上没有 claim 目录，重试返回原回执。释放八个 Run 后，R3 `fcb397bf…` 在同一对话选择 R1 作为前驱，模型请求包含 R1 的事实，汇报返回该事实。本地模型端点记录的 73 个请求均未包含 R2 输入。Pod 定位使用本地夹具。