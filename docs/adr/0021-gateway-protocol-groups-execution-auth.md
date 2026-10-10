# ADR 0021: 网关三协议分组与执行授权校验

- **状态**：Proposed（与 ADR 0020 的验证门槛同步）
- **日期**：2026-10-08
- **关联**：#234、#232；ADR 0003、0010、0011、0019、0020；`internal/gateway/proxy.go`；infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`
- **部分取代**：
  - ADR 0003：数据面白名单和「数据面无 per-worker token」，只对新增的执行入口失效，`:8080` 不变。
  - ADR 0010 决策 1：全局单上游改为每协议一个生效槽。
  - ADR 0011：activeAlias 的判定范围扩展到每个协议槽。
  - 其余决策不变，ADR 0019 全部保留。

## 背景

- **数据面现状。** `:8080` 只放行 `POST /v1/responses` 和 `GET /v1/models`（`proxy.go:70`），丢弃入站 `Authorization`，注入上游 Bearer（`proxy.go:104-107`）。ingress 只允许 `codex-worker` 和 CP 访问。Deployment 在 infra-gitops 中固定 `replicas: 1`，采用默认的 RollingUpdate。
- **Secret 现状。** 只有一个生效槽 `upstream-base-url`/`upstream-api-key`，外加预置组 `upstream-<alias>-*`；activeAlias 按值全等判定，同一对值只能有一个别名（ADR 0011）。管理写采用 persist-first（ADR 0019），旧 CP 严格解码，遇到新字段会拒绝。
- **协议需求。** 模型由调用方按次选择、不固定，所以协议也随模型变化，三种协议都需要可用。现状是 Codex 用 Responses，benchmark 现有实验用 Chat Completions。#232 在旧凭据上发现了针对 Codex 客户端的限制。
- **授权语义。** 生命周期由 ADR 0020 决策 4 定义：CP 签发、网关本地校验、状态只在内存、丢失后旧令牌失效。本 ADR 只负责落实。

## 决策

### 1. 三协议分组

- **固定三个协议组**：`responses`、`chat`、`messages`，分别对应 `POST /v1/responses`、`POST /v1/chat/completions`、`POST /v1/messages`。原生透传，不做协议转换。
- **每组一个生效槽。**
  - `responses` 沿用 `upstream-base-url`/`upstream-api-key`，零迁移，Codex 路径不变。
  - 新增 `chat-upstream-*` 和 `messages-upstream-*`。
  - 启动时仍只要求 `responses` 槽合法。另外两组未配置时，对应路由返回 503，不访问上游。
- **预置组保持全局别名**，ADR 0011 的整对值唯一不变。按协议激活：任意预置组都可以成为某个协议的默认项，这就实现了「每组可保存多条、只有一个默认」。
  - 不给预置组加协议字段：同一中转站 key 通常同时服务多种协议，按组复制值会违反整对值唯一。
  - activeAlias 按每个槽分别比较取值（读取端点见 §4）。
- **凭据注入。** 先删除全部入站凭据头（`Authorization`、`Proxy-Authorization`、`x-api-key`）；`responses`/`chat` 注入 Bearer，`messages` 注入 `x-api-key`。
- **不选路。** 不做同协议多 key 选路、轮询或失败换 key；上游拒绝原样返回。
- **快照。** 三个槽放在同一个不可变快照里，共用一个 generation，请求开始时捕获（沿用 ADR 0003）。
  - 默认项变更会影响在途 execution 的后续请求。
  - 执行记录里的出口身份是受理时各槽的指纹，不保证整个执行期间不变。
- **启用新协议前**，运维须先用该组默认渠道跑通 Pi 原生工具轮。这是运维前置检查，不是代码门禁。

### 2. 执行入口 `:8082`

- **新增独立监听 `:8082`**，只服务三个协议的 POST 路径，不提供 `/v1/models`。
- **`:8080` 保持 ADR 0003 原样**，Codex 无 token 的契约不变。
- **防绕过依靠网络层**，由 infra-gitops 落实：
  - 执行命名空间的 egress 只允许网关 `:8082` 和 DNS；
  - 网关 ingress 对执行命名空间只开放 `:8082`；
  - 执行 Pod 不能通过 TCP 直连 newapi 或公网（DNS 隐道风险见 ADR 0020）。
- **逐请求校验**，任一项不满足就拒绝，不触达上游：
  1. 从 Bearer 或 `x-api-key` 取出令牌，按摘要查内存中的登记；
  2. 令牌未撤销、未到期；
  3. 协议在授权集合内；
  4. 请求体的 `model` 在授权集合内。请求体先完整缓冲再解析 JSON，单请求 32 MiB 上限不变；另设 `:8082` 全局在途缓冲字节上限，超出则返回 503，不访问上游；
  5. 请求数未超限：受理即计数，上游失败也算；
  6. 并发未超限：响应结束时释放。
- **拒绝响应**：401（令牌无效）、403（协议或模型不允许）、429（超出限额），都带机器可读的错误码。
- **不强制的范围。** 不强制输出 token 数，也不做金额预算。

### 3. 授权登记（管理面 `:8081`）

- **接口。**
  - `PUT /admin/executions/{id}/authorization`：内容相同时幂等，内容冲突返回 409。
  - `DELETE` 同一路径：撤销，幂等。
  - 只接受 admin token。
- **只存在于进程内存**，不写 Secret，不在 ADR 0019 的范围内。返回 200 表示本进程已登记。
- **实例 ID。** 网关每次启动随机生成 `instanceId`，登记响应体带该字段，并以响应头 `X-Gateway-Instance-Id` 出现在 `:8081` 的全部响应中（含 `GET /admin/health`、`POST /admin/probe`）。**`GET /admin/health` 与 `POST /admin/probe` 的响应体保持原结构不变**：旧 CP 的 `gatewayclient.decodeLimited` 开了 `DisallowUnknownFields`，响应体多一个字段会让旧 CP 的 health/probe 报 bad_response，与「网关先升级」（见迁移）冲突。CP 据此发现登记丢失，并把在途 execution 标记为 `authorization_lost`（ADR 0020 决策 4），而不是让它表现为模型错误。
- **到期清理。** 网关按到期时间清除登记，并限制登记总数，防止内存无界增长。
- **单副本 + `Recreate`。** 网关 Deployment 改用 `Recreate`，与 CP 一致。不这样做的话，RollingUpdate 期间新旧 Pod 同时在 Service 后面：登记可能落在即将退出的旧 Pod，请求却被分到没有登记的新 Pod，形成随机 401。改成多副本前须重新评估本 ADR。

### 4. 管理写保持 persist-first

- **新槽走新端点。** `/admin/config`、`/admin/upstreams` 及其响应结构不变，只代表 `responses` 槽，以免旧 CP 因严格解码而失败。新槽使用：
  - `GET/PUT /admin/protocols/{protocol}/config`
  - `GET /admin/protocols/{protocol}/upstreams`：结构与 `/admin/upstreams` 相同，`activeAlias` 按该槽判定。按槽的 activeAlias 只走这个端点，不向 `/admin/upstreams` 加字段。
  - `POST /admin/protocols/{protocol}/upstreams/{alias}/activate`
  - 旧网关对这些路径返回 404，新 CP 因此直接失败，不会误写 `responses` 槽，也不回落旧端点读取。
- **语义全部沿用 ADR 0019**：先确认 Secret、再发布；confirmation、预算、未知态处理和迁移冻结都不变。
- **契约同步**：`openapi/gateway.yaml` 和 `openapi/openapi.yaml` 一起改。

### 5. CP 不做凭据兼容预拒绝

CP 受理时只检查本次执行获准的协议、模型和额度，不根据上游凭据的客户端兼容元数据预先拒绝。main 上没有这类检查，本条是为了防止以后引入。渠道限制写进运维说明；上游拒绝原样返回。

## 被否决的方案

- **签名令牌**：网关重启后计数归零，但令牌仍然有效。
- **持久化计数**：要么新增持久写路径，要么与 Secret 写路径耦合。
- **给 `:8080` 加鉴权**：会破坏 Codex 现有的无 token 契约。
- **给预置组加协议字段**：见决策 1。
- **协议转换**：#234 明确不做。

## 代价 / 残余风险

- 令牌任务可读，任务可以在额度内随意使用。
- 网关重启会让在途 execution 失败（`authorization_lost`）。改为 `Recreate` 后，每次网关发布都会让 Codex 的 `:8080` 短暂不可用。
- 按 ADR 0010，轮换 key 时要同时更新预置组和生效槽；现在一个预置组可能同时是三个协议的默认项，需要同步的生效槽最多有三个。
- `:8082` 先缓冲整个请求体再转发，内存占用最多达到 32 MiB × 并发请求数，只能靠全局缓冲上限养住。缓冲也会增加首字节延迟。
- 共享的默认渠道一旦限流，也会影响 Codex。
- 网关失守等于全部上游 key 泄露，这一点与 ADR 0003 相同。
- 解析请求体中的 `model` 会增加 CPU 开销，并依赖各协议的字段格式。

## 迁移

前置：infra-gitops 中网关 Deployment 改为 `strategy: Recreate`。之后按依赖方向分两类、分两次发布：

**1. 协议槽与管理写端点（§1 槽、§4，#236）：遵循 ADR 0019。**

- 升级：冻结管理写 → 新 CP → 新网关（新槽可缺省，`:8080` 不变）→ 核验后解冻。
- 回滚：冻结管理写 → 先回退网关 → 再回退 CP → 核验后解冻。
- 两个混版方向都安全：新网关的 `/admin/config`、`/admin/upstreams` 结构不变；新 CP 遇到旧网关的 §4 端点（404）会明确失败，不写 `responses` 槽。仍按 ADR 0019 的顺序执行，以便将来管理写契约变化时沿用同一纪律。

**2. 执行入口与授权登记（§2、§3）：CP 依赖网关新端点，网关先、CP 后。**

- 升级：网关（含 `:8082` 与授权登记端点）→ infra-gitops 的 `:8082` Service 和 NetworkPolicy → CP。
- 回滚：CP → infra-gitops → 网关。

两类不在同一窗口合并发布：先完成第 1 类并核验，再发布第 2 类；回滚时先退第 2 类，再退第 1 类。

## 验证

- 授权行为按 ADR 0020 验证门槛第 2 项。
- 以下各项在测试中逐项覆盖：
  - 三个协议的路由与凭据头注入；
  - 未配置的组返回 503；
  - 从执行命名空间访问 `:8080` 和公网会被拒绝；
  - 旧 CP 读取新网关的 `/admin/config` 和 `/admin/upstreams` 不出错；
  - 网关重启后 `instanceId` 变化（响应头与登记响应体），旧令牌 401，并被 CP 识别；
  - 旧 CP 的严格解码（`DisallowUnknownFields`）读取新网关的 `/admin/health` 与 `/admin/probe` 不出错，响应体字段与现状一致，实例 ID 只在响应头；
  - 全局缓冲上限触发后返回 503，且不访问上游。
- 每个启用的协议组都需在其默认渠道上跑通一次 Pi 原生工具轮。
