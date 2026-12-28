# ADR 0022: llm-gateway 按协议服务，不适配 agent

- **状态**：Accepted

## 背景与约束

Codex、OMP 与临时运行时可以消费不同原生协议，同一种 agent 也可能选择不同上游。按产品名定义网关端口会把客户端适配逻辑带进数据面，并迫使每次增加 agent 都修改代理拓扑。

网关应按明确协议服务，客户端负责原生配置。协议可用、模型目录可读和实际推理兼容必须分别表达，不能用一个 Responses 探针替代其他协议。

## 替代方案与取舍

- **每 agent 独立端口与配置**：默认接入直接，但复制凭据、发现和代理逻辑，客户端与出口耦合。
- **统一协议转换网关**：可以掩盖部分客户端差异，却需要维护流式、工具及错误映射，改变原生协议语义。
- **三协议原样服务，按入口区分授权**：采用。协议槽与 agent 解耦，常驻和执行仍保留不同权限生命周期。

## 设计

`:8080` 常驻入口和 `:8082` 临时入口均提供 Responses、Chat Completions、Messages 原生代理；`:8081` 为管理面。不按 agent 扩端口，不做协议转换、同协议多 key 选路、失败换组或模型请求重放。

每协议只有一个默认槽，三槽都可为空，未配置返回 `503 protocol_not_configured`。请求按协议取槽并捕获快照；切换只影响之后请求，不为整个 execution 固定出口。

常驻入口只凭受控网络可达性授权，无调用 token 或可选鉴权开关。临时入口保留令牌期限/撤销、协议/模型、次数/并发与重启丢失语义，见 [ADR 0021](./0021-gateway-protocol-groups-execution-auth.md)。提取 Bearer 时优先于 x-api-key，选中凭据无效不尝试另一个。两入口转发前删除 Authorization、Proxy-Authorization、x-api-key，再按协议注入上游凭据。

## 发现与配置

模型目录按显式协议和预置组查询，不聚合、不建缓存或 provider 框架。管理 `/admin/upstream-models` 的 alias 空或缺省取协议默认组；常驻 `/v1/models` 只查协议默认组。protocol 缺省 Responses，显式空/未知拒绝。Responses/Chat 用 OpenAI 目录契约，Messages 用 Anthropic 目录契约，分页与预算有界。

目录可达不证明推理、工具或 agent 兼容，查询失败不阻止合法配置保存、切换或调用。不自动回滚、换 key 或构造测试会话；Codex catalog 保持独立。`/healthz` 仅服务存活，不提供 Responses-only health/probe。

配置只来自 Kubernetes Secret，不保留 static 环境变量源或 `/admin/metrics` 热载计数入口。CP 直接写配置，不做旧网关能力预探测；写后确认、未知与禁止重定向重放见 [ADR 0019](./0019-gateway-persist-first.md)。

## 理由与风险

共享协议服务避免 agent 适配逻辑侵入网关；不同入口保留不同授权生命周期。网络可达就是常驻权限，不能单独撤销某个客户端；执行 namespace 不得绕过授权访问常驻/管理面或直连上游。静态策略不能代替实际连通性证据。

网关不管理 CP 任务、Pod 或产物。CP 离线不妨碍常驻调用或有效执行授权；网关重启后原授权失效，CP 不自动重签，也不因此销毁已就绪的 Sandbox。HTTP 真源为 `contracts/http/gateway.yaml`。

## 后果与重新评估条件

同一协议的消费者共用默认槽，某客户端切换上游会影响后续同协议调用。需要同协议多出口或调用方隔离时，必须先定义路由身份和授权；不能将目录 alias、模型名或 agent 名暗中升级为选路键。
