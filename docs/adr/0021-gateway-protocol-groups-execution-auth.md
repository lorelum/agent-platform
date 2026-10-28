# ADR 0021: 网关三协议分组与执行授权校验

- **状态**：Proposed（与 ADR 0020 的验证门槛同步）
- **日期**：2026-10-08
- **关联**：#234、#232；ADR 0003、0010、0011、0019、0020
- **部分取代**：
  - ADR 0003：数据面白名单和「数据面无 per-worker token」，只对新增的执行入口失效，`:8080` 不变。
  - ADR 0010 决策 1：全局单上游改为每协议一个生效槽。
  - ADR 0011：activeAlias 的判定范围扩展到每个协议槽。
  - 其余决策不变，ADR 0019 全部保留。

## 背景

- **数据面现状。** `:8080` 只放行 `POST /v1/responses` 和 `GET /v1/models`，丢弃入站 `Authorization`，注入上游 Bearer。Deployment 固定 `replicas: 1`，默认 RollingUpdate。
- **Secret 现状。** 一个生效槽 `upstream-base-url`/`upstream-api-key`，外加预置组 `upstream-<alias>-*`；activeAlias 按值全等判定，同一对值只能有一个别名（ADR 0011）。管理写 persist-first（ADR 0019），旧 CP 严格解码，遇到新字段会拒绝。
- **协议需求。** 模型由调用方按次选择，协议随之变化，三种协议都需要可用。#232 在旧凭据上发现了针对 Codex 客户端的限制。
- **授权语义。** 由 ADR 0020 决策 4 定义：CP 签发、网关本地校验、状态只在内存、丢失后旧令牌失效。本 ADR 只负责落实。

## 决策

### 1. 三协议分组

- **固定三个协议组**：`responses`、`chat`、`messages`，对应 `POST /v1/responses`、`/v1/chat/completions`、`/v1/messages`。原生透传，不做协议转换。
- **每组一个生效槽。** `responses` 沿用 `upstream-base-url`/`upstream-api-key`（零迁移）；新增 `chat-upstream-*`、`messages-upstream-*`。启动只要求 `responses` 槽合法，另两组未配置时对应路由返回 503，不访问上游。
- **预置组保持全局别名**，整对值唯一不变（ADR 0011）。任意预置组都可成为某个协议的默认项。不给预置组加协议字段：同一中转站 key 通常服务多种协议，按组复制值会违反整对值唯一。activeAlias 按槽分别比较（读取端点见 §4）。
- **凭据注入。** 先删除全部入站凭据头（`Authorization`、`Proxy-Authorization`、`x-api-key`）；`responses`/`chat` 注入 Bearer，`messages` 注入 `x-api-key`。
- **不选路。** 不做同协议多 key 选路、轮询或失败换 key；上游拒绝原样返回。
- **快照。** 三个槽在同一个不可变快照里，共用一个 generation，请求开始时捕获（沿用 ADR 0003）。默认项变更会影响在途 execution 的后续请求，执行记录里的出口身份是受理时各槽的指纹，不保证整个执行期间不变。

### 2. 执行入口 `:8082`

- **独立监听 `:8082`**，只服务三个协议的 POST 路径，不提供 `/v1/models`。`:8080` 保持 ADR 0003 原样。
- **防绕过靠网络层**（infra-gitops）：执行命名空间 egress 只允许网关 `:8082` 和 DNS；网关 ingress 对执行命名空间只开放 `:8082`。执行 Pod 不能通过 TCP 直连 newapi 或公网（DNS 隐道风险见 ADR 0020）。
- **逐请求校验**，任一项不满足就拒绝，不触达上游：
  1. 从 Bearer 或 `x-api-key` 取令牌，按摘要查内存登记；
  2. 未撤销、未到期；
  3. 协议在授权集合内；
  4. 请求体 `model` 在授权集合内。请求体先完整缓冲再解析，单请求 32 MiB 上限不变；另设 `:8082` 全局在途缓冲字节上限，超出返回 503；
  5. 请求数未超限：受理即计数，上游失败也算；
  6. 并发未超限：响应结束时释放。
- **拒绝响应**：401（令牌无效）、403（协议或模型不允许）、429（超出限额），带机器可读错误码。
- **不强制**输出 token 数和金额预算。

### 3. 授权登记（管理面 `:8081`）

- **接口。** `PUT /admin/executions/{id}/authorization`：内容相同幂等，冲突 409；`DELETE` 同一路径：撤销，幂等。撤销只作用于本进程已登记的条目：已登记条目撤销后，其令牌不能重新登记；未知 id 的撤销是空操作（返回 200，不产生状态），之后同 id 的 PUT 可正常登记。CP 不得对已发出撤销的 execution 再次 PUT（CP 侧不变量，见 #244）。只接受 admin token。
- **只存在于进程内存**，不写 Secret，不在 ADR 0019 的范围内。
- **限额。** 登记携带的限额由 CP 给定；网关只设固定上限（登记总数、单执行请求数与并发、缓冲字节），不做策略配置。到期登记由网关清除。
- **实例 ID。** 网关每次启动随机生成 `instanceId`，登记响应体和 `:8081` 全部响应的头 `X-Gateway-Instance-Id` 都带它。CP 据此发现登记丢失，把在途 execution 标记为 `authorization_lost`（ADR 0020 决策 4）。
  - #331 退役 Responses-only 的 health/probe 接口；实例 ID 仍从 `/admin/config` 响应头读取，执行授权不依赖上游探测。
- **单副本 + `Recreate`。** 否则 RollingUpdate 期间登记可能落在即将退出的旧 Pod，请求却被分到无登记的新 Pod，形成随机 401。改多副本前须重新评估本 ADR。

### 4. 管理写保持 persist-first

- **新槽走新端点。** `/admin/config`、`/admin/upstreams` 及其响应结构不变，只代表 `responses` 槽。新槽使用：
  - `GET/PUT /admin/protocols/{protocol}/config`
  - `GET /admin/protocols/{protocol}/upstreams`（`activeAlias` 按该槽判定，不向 `/admin/upstreams` 加字段）
  - `POST /admin/protocols/{protocol}/upstreams/{alias}/activate`
- 旧网关对这些路径返回 404，新 CP 因此直接失败，不会误写 `responses` 槽，也不回落旧端点。
- **语义全部沿用 ADR 0019。** `openapi/gateway.yaml` 与 `openapi/openapi.yaml` 一起改。

### 5. CP 不做凭据兼容预拒绝

CP 受理时只检查本次执行获准的协议、模型和额度，不根据上游凭据的客户端兼容元数据预先拒绝。渠道限制写进运维说明；上游拒绝原样返回。

## 被否决的方案

- **签名令牌**：网关重启后计数归零，令牌仍然有效。
- **持久化计数**：要么新增持久写路径，要么与 Secret 写路径耦合。
- **给 `:8080` 加鉴权**：破坏 Codex 的无 token 契约。
- **给预置组加协议字段**：见决策 1。

## 代价 / 残余风险

- 令牌任务可读，任务可在额度内随意使用。
- 网关重启会让在途 execution 失败（`authorization_lost`）；`Recreate` 使每次网关发布都让 Codex 的 `:8080` 短暂不可用。
- 轮换 key 时（ADR 0010），一个预置组可能同时是三个协议的默认项，需同步最多三个生效槽。
- `:8082` 先缓冲整个请求体：内存最多 32 MiB × 并发请求数，靠全局缓冲上限兜住，并增加首字节延迟。
- 共享的默认渠道一旦限流，也会影响 Codex。
- 网关失守等于全部上游 key 泄露（同 ADR 0003）。

## 迁移

前置：infra-gitops 中网关 Deployment 改为 `strategy: Recreate`。分两类、两次发布；先完成第 1 类并核验，再发布第 2 类，回滚顺序相反。

1. **协议槽与管理写端点（§1 槽、§4，#236）：遵循 ADR 0019。**
   - 升级：冻结管理写 → 新 CP → 新网关 → 核验后解冻。
   - 回滚：冻结管理写 → 先回退网关 → 再回退 CP → 核验后解冻。
2. **执行入口与授权登记（§2、§3）：网关先、CP 后。**
   - 升级：网关 → infra-gitops 的 `:8082` Service 和 NetworkPolicy → CP。
   - 回滚：CP → infra-gitops → 网关。

#331 诊断退役单独遵循 CP（含控制台）先、网关后；回滚先网关、后 CP，避免旧控制台请求已退役端点。不涉及 worker 组合升级。

## 验证

- 授权行为按 ADR 0020 验证门槛第 2 项。
- 测试覆盖：三协议路由与凭据头注入；从执行命名空间访问 `:8080` 和公网会被拒绝（网络层，由 infra-gitops 落实后验证）；未配置的组返回 503；旧 CP 严格解码读取新网关的 `/admin/config`、`/admin/upstreams` 不出错；退役的 health/probe 返回 404；重启后 `instanceId` 变化、旧令牌 401；缓冲上限触发返回 503 且不访问上游。
- 每个启用的协议组须先在其默认渠道上跑通一次 Pi 原生工具轮（运维前置检查，不是代码门禁）。
