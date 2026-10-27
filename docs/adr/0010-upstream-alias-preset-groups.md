# ADR 0010: 上游预置组与 profile 的引用式绑定——全局单上游、凭据不出 Secret

- **状态**：Accepted（方案经 Issue #144 对齐结论定稿，实现随 #146 PR 合入）
- **日期**：2026-09-17
- **决策者**：jianghan（Issue #144：全局单上游 / 引用而非拥有 / 禁用纯「profile 直持 baseURL」三选一拍板；Issue #146：v2 粒度拍板——不再按层拆 issue）
- **关联**：Issue #144（对齐结论与延迟矩阵）、Issue #146（v2 实现与验收）、ADR 0003（网关数据面/管理面与 Secret 热载边界）、ADR 0004（网关直连 HTTPS 上游与 443 出向）、`internal/gateway/secretsource.go`、`internal/k8s/upstream.go`、`openapi/openapi.yaml`、`openapi/gateway.yaml`、`deploy/baseline/manifests/llm-gateway-secrets.yaml.example`

## 背景

### 问题

数据面三层是 **framework 客户端（codex / pi / opencode）→ 网关（OpenAI 协议透明代理，零 framework 逻辑）→ 唯一上游**：上游凭据（baseURL + key）只存网关 Secret，客户端 provider 指向网关。这带来两个错配：

1. **模型目录是 per-framework 资源，上游却是全局资源**。`CatalogProfile` 只有 `id/framework/name/data`，零上游引用；而模型名单实为上游专属（deepseek 只在中转站、gpt 只在直连）。控制台的「获取上游模型」恒取**当前**全局上游，编辑某个 profile 时看到的可能是另一个上游的名单；编辑页绑定错模型后，激活成功但运行时 404。
2. **换上游只能命令行**。控制台此前无上游写入口（#137 限定只读），切换靠 `kubectl patch` Secret；且"这个 profile 属于哪个上游"没有任何机器可读的表达。

同时有一个必须先排除的方案：**让 profile 直接持有 baseURL/key**。

### 约束与决策驱动

- **profile 直持凭据是写权限放错层**：在某个 profile 里改 baseURL，实际效果是**全局切换**（网关只有一个生效槽），会把其它 framework 的 worker 一起切走；且 N 份 profile 副本必然漂移。
- **密钥红线**：key 只能存在于集群 Secret；任何"经过控制面内存再写回 Secret"的拷贝路径都会让 key 进入 CP 进程与 K8s API 请求体（#144 明确否决）。
- **网关内核零改动**：ADR 0003 的快照/watch/代理语义已验证；上游选择属**管理面**职责，不应侵入数据面内核。
- **延迟矩阵**（#144 结论 5）：上游切换 = 网关全局、Secret watch 秒级热生效、影响全部 worker 的下一次请求；catalog 激活 = per-container、startup-only、pod 重建 30s+。二者是两步，编排上先切上游后激活目录。
- 迁移必须**零回填**、无兼容期：`upstream_alias` 纯新增可空列，存量 profile 由操作者手动补关联。

## 决策

**1. 维持全局单上游。** 网关同一时刻只有一个生效槽；per-container 上游路由（按容器分发到不同上游）形态大且无当前需求，真需要时另立 ADR。

**2. 绑定 = 引用而非拥有。** `CatalogProfile` 新增可空字段 `upstreamAlias`（`null` = 未关联），只是**引用**一个预置上游组的名字；baseURL/key 仍然只存在于网关 Secret：

- 生效槽保持 `upstream-base-url` / `upstream-api-key` 两键不变（网关内核零改动）；
- 新增**可选**预置组键 `upstream-<alias>-base-url` / `upstream-<alias>-api-key`，由集群侧维护，`alias` 匹配 `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`；
- **切换走网关管理面**：`POST /admin/upstreams/{alias}/activate` 只接受别名，网关在进程内把预置组两键拷入生效槽——key 全程不出 Secret 语义边界（不进控制面内存、不进日志、不回显）；复用既有 `Store.Apply`（generation 递增 / 幂等 / 异步写回 Secret）。控制面只暴露 `POST /v1/gateway/upstreams/{alias}/activate` 转发别名；
- 手输 baseURL+key 的 `PUT /v1/gateway/config` 保留为手动切换路径（与 alias 激活并列，不是替代关系）。

**3. 当前生效组由取值判定，不新增状态。** `GET /v1/gateway/upstreams` 返回预置组别名列表与 `activeAlias`：生效槽取值与恰好一个预置组完全一致时返回该组；无匹配（例如手工 PUT 之后）、多匹配或无快照均为 `null`。不持久化"上次激活的别名"，因此进程重启、Secret 外部 patch、手工切换都自动一致。

**4. alias 只影响读与标注，不参与激活链。** 已注入容器的 catalog 仍是 ConfigMap 快照；切换上游不改其内容，模型差异在请求时才暴露。UI 因此把两者呈现为「两步各自生效」。

**5. 取数按 alias 分流。** `GET /v1/catalog/upstream-models?alias=` 用预置组凭据拉名单（缺省仍为当前生效上游）；控制面直读 Secret（既有做法）以获取凭据与列出别名，凭据只进请求头。

## 后果

**正面**

- 「这个 profile 属于哪个上游」成为机器可读字段：控制台列表可标注命中/未命中当前生效组，编辑页与激活软校验按同一 alias 取数，消除"看到错名单"与"激活后 404"两个痛点。
- key 的流转面没有扩大：新增路径只有「Secret → 网关进程 → Secret」的组内拷贝，控制面从头到尾只见到别名。
- 网关内核（快照 / watch / 代理）与 catalog 激活链零改动，回归面集中在管理面与 CP。

**代价与约束**

- Secret 键命名规则在两侧各有一份实现（`internal/gateway` 与 `internal/k8s` 的常量，后者以注释声明与前者同语义）——与既有生效槽键的现状一致，靠两侧测试钉住；副作用是新增预置组需要集群侧操作（非控制台自助）。
- `activeAlias` 依赖"生效槽取值等于预置组取值"的比对：若同一 baseURL+key 被两个别名同时定义，返回 `null`，不按字典序猜测；手工 PUT 写入手工值时无匹配组（`null`），这是刻意的语义（不是"上次激活过谁"）。
- 预置组不是凭据的独立副本：**轮换 key = 预置组与生效槽都要改**（生效槽可再次 activate 完成同步）。这是"唯一生效槽"设计的必然代价，换来的是数据面读取路径零分叉。
- 迁移新增可空列、零回填；存量 profile 未关联期间行为与 v1 完全一致（UI 回落到「当前全局上游」）。

## 被否决的方案

- **profile 直持 baseURL/key（纯 B 形态）**：写权限放错层（在 profile 里改 baseURL 实为全局切换，会连带切走其它 framework 的 worker），且 N 份凭据副本必然漂移、key 进入控制面与数据库。仅保留其"一页编辑"的交互直觉，用聚合呈现（profile 页展示关联上游 + 跳转上游编辑区）满足，不合并所有权。
- **per-container 上游路由**：网关按容器分发到不同上游，形态大、无需求；且与"framework 客户端不感知真实上游"的既有边界冲突。
- **控制面 patch Secret 完成切换**：key 会经过 CP 内存与 K8s API 请求体，直接违反密钥红线。
- **预置组多生效槽并存**（每个 alias 一个生效槽，客户端指定）：等于把上游选择下推到客户端，与"客户端零上游感知"及 ADR 0003 的代理边界冲突。
