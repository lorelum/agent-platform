# ADR 0003: llm-gateway v2 的数据面、管理面与 Secret 热载边界

- **状态**：Accepted（2026-09-09 维护者审核通过）
- **日期**：2026-09-09
- **决策者**：OutsrYingq
- **关联**：Issue #66；`docs/adr/0001-go-migration.md`；`docs/adr/0002-worker-runtime-appserver-topology.md`

## 背景

### 问题

当前仓库的 LLM 网关由 nginx 作为独立 Deployment 提供：worker 通过稳定的 `gateway:8080` Service 访问 `/v1`，上游地址和 API key 由集群侧 Secret 提供，nginx 在启动时将配置烘焙进运行配置。现有基线还约定了精确的上游路径透传、SSE 流式转发、32 MiB 请求体上限和 worker 不持有真实上游 key。

M1-a 需要用自研 Go 网关替换 nginx，同时增加独立管理面、运行期 Secret watch 热载和管理 API 写回 Secret。该变更同时影响服务拓扑、HTTP 契约、认证边界、配置持久化、故障处理和部署切换；若不统一决策，以下行为会出现不兼容实现：

- upstream URL 是否允许带 path，以及请求路径如何拼接；
- 数据面和管理面的监听、认证与网络可达边界；
- 配置替换时在途请求是否继续使用旧 key；
- Secret 删除、watch 断线或 Secret 内容损坏时是否立即停止数据面；
- 管理 API 写入与 Kubernetes Secret 外部修改并发时的胜负语义；
- gateway 二进制是否沿用 control-plane 的 client-go 依赖；
- SSE 的响应头超时、空闲超时和总时长边界。

### 约束与决策驱动

- 现有 worker 调用地址保持为 `http://gateway:8080/v1`，避免下游配置迁移。
- 现有 `upstream-base-url` 的真实基线是 origin-only，例如 `http://<node-ip>:3000`；网关不能引入隐式 `/v1` 补全或 base path 拼接。
- worker 当前不依赖 OpenAI Authorization，真实上游 key 只应由 gateway 持有并注入；数据面不在本 ADR 中新增 per-worker token。
- 上游流式响应不设置总时长上限，但必须保留可治理的无字节空闲超时，避免网络断裂造成无限挂起。
- ADR 0001 的 client-go 技术选择适用于 Go control-plane；gateway 是独立二进制，需要明确是否采用不同依赖边界。
- `openapi/openapi.yaml` 是 control-plane API 的契约源，不应把独立 gateway 管理 API 混入并生成 agent-runtime 类型。
- `deploy/baseline/` 是已验证基线；替换 nginx 前必须提供并行验证、回退和 baseline 回归路径。

## 考虑的选项

### 选项 A：独立 Go gateway、双监听、原子配置快照与 Secret watch（选择）

- 方案：使用标准库 `net/http` + `httputil.ReverseProxy` 实现独立 gateway Deployment；`:8080` 提供严格白名单数据面，`:8081` 提供 Bearer 保护的管理面。配置由不可变快照持有，配置更新原子替换；Kubernetes Secret 通过标准库 REST watch 热载，管理 API 更新通过 JSON Merge Patch 异步写回。
- 优点：保留 `gateway:8080` 稳定入口；数据面和管理面边界清晰；上游 key 不下发给 worker；可以在不重启 Pod 的情况下轮换配置；在途请求可以持旧快照完成。
- 缺点 / 风险：需要自行维护最小 Kubernetes watch/relist/patch 客户端；需要处理 token 轮换、watch 断线、resourceVersion 冲突和 Secret 删除后的 last-known-good 语义；Go 代理的 SSE 与 POST 重试边界需要专门测试。
- 迁移与回退：先以 v2 Deployment/Service 并行验证；验证通过后切换稳定 `gateway:8080` Service 到 Go gateway；失败时恢复旧 nginx Deployment 和原有配置烘焙路径。

### 选项 B：继续使用 nginx，Secret 变更通过 rollout restart 生效

- 方案：保持现有 nginx Deployment、配置模板和启动时 envsubst；Secret 更新后由运维显式 rollout restart。
- 优点：实现和运行时风险最低；现有基线已经验证；不需要 gateway 管理 API、watch 客户端或新的 RBAC。
- 缺点 / 风险：无法提供 M1-a 要求的管理 API、运行期热载和异步写回；key 轮换需要重启；配置状态和运维操作无法由 gateway 统一观测；无法承载后续管理能力。
- 迁移与回退：无需迁移，但无法完成 M1-a 目标；只能作为 Go gateway 验证失败时的回退方案。

### 选项 C：独立 Go gateway，但引入 client-go 和可配置 base-path 代理

- 方案：gateway 使用 client-go informer/patch，并支持 upstream URL 携带 path，通过路径拼接适配不同上游部署。
- 优点：Kubernetes watch 语义更完整；未来可以支持带子路径的上游。
- 缺点 / 风险：把 control-plane 的 client-go 依赖扩展到 gateway 镜像；扩大二进制、镜像和依赖面；base-path 拼接会引入 `/v1/v1` 等兼容事故；当前 Secret 基线并不需要该泛化能力。
- 迁移与回退：可以回退到选项 A，但需要移除依赖并重新验证 gateway 镜像与 RBAC。

## 决策

采用**选项 A**，建立独立的 Go `llm-gateway`，并冻结以下边界。

### 数据面

- gateway 在同一个 Pod 内监听 `:8080` 数据面和 `:8081` 管理面。
- 数据面只接受：`POST /v1/responses` 和 `GET /v1/models`；其他路径、尾斜杠和方法组合 fail-closed，按契约返回 404。该 404 是代理白名单的有意选择，与 control-plane `/healthz` 对已知路径错误方法返回 405 的语义不同。
- `upstream-base-url` 必须是 origin-only 的 HTTP(S) URL：不允许非空 path、query、fragment、userinfo 或非法 scheme。
- 上游请求 path 和 query 原样透传；不做 base path 拼接、不自动补 `/v1`。
- 丢弃入站 `Authorization` 与 `Proxy-Authorization`，只注入当前配置快照中的上游 Bearer key。
- 使用 `ResponseHeaderTimeout=60s`；响应开始后没有总时长限制，但默认使用与 nginx 基线对齐的 300 秒无字节空闲超时。该空闲超时不是总时长上限。
- 不对 `POST /v1/responses` 做应用层重试，也不人为制造可重放的请求体；必须通过测试验证连接复用失效场景不会产生重复上游 POST。
- 默认请求体上限为 32 MiB。已知 `Content-Length` 超限时，在建立上游请求前返回 413；未知长度请求由 `MaxBytesReader` 兜底。

### 管理面

- 管理面通过独立 Bearer admin token 认证；admin token 与上游 API key 分离。
- 管理 API 契约单独记录在 `openapi/gateway.yaml`，不并入 control-plane 的 `openapi/openapi.yaml`，也不生成 `agent-runtime/src/generated/api.ts`。
- `GET /admin/config` 只返回非敏感配置、generation、持久化状态和 key fingerprint；key 明文永不回显。
- fingerprint 为原始 key 字节 SHA-256 十六进制摘要的前 8 位与后 4 位。
- `PUT /admin/config` 采用字段级幂等语义：字段 absent 或 JSON `null` 表示不修改，显式空字符串返回 400。先构造并校验完整新快照，再原子替换内存配置，随后异步写回 Secret；有效配置发生实际变化时返回 202 Accepted 并表达 `pending`，与当前 snapshot 完全相同时返回 200 OK，不递增 generation、不触发 Secret patch。
- #331 删除旧 Responses-only 的 `/admin/health`、`/admin/probe` 及 CP 对应代理和缓存。控制台各协议行复用既有模型目录读取端点探测各自默认槽，不新增健康 API；目录可达不代表推理调用成功。
- Kubernetes readiness/liveness 使用管理监听 `:8081` 上的进程级 `/healthz`，不要求 admin Bearer，只判断进程与本地合法配置，不把上游健康状态耦合到 readiness；上游状态由管理面表达。探针所需的节点/kubelet ingress 放行由部署策略明确。

### 配置快照和故障处理

- 配置由不可变 `ConfigSnapshot` 表示，通过原子指针替换。
- 请求开始时捕获 snapshot；在途请求继续使用旧 snapshot，新请求使用新 generation。
- 启动时没有合法配置则 fail-closed，不提供无 key 或非法 URL 的数据面服务。
- 运行期 Secret 被删除、暂时不可读、watch 断开或新内容非法时，保留最近一次合法 snapshot 继续服务；管理面进入 degraded/persistence failed 状态并记录非敏感告警。
- Secret 删除不定义为立即撤销内存 key 的机制；如需紧急停流，必须通过独立的部署、网络或后续 break-glass 机制完成。

### Secret watch、写回和依赖边界

- gateway 通过 ServiceAccount 访问指定 namespace 中的 `llm-gateway-secrets`，显式处理 ADDED、MODIFIED、DELETED、BOOKMARK、ERROR；watch 断线使用有上限的退避和 jitter 重连，410 Gone 触发 relist。
- 每次新建 apiserver 请求或 watch 连接时重新读取 projected ServiceAccount token 文件，不缓存 token；不把旧 token 带入重连。
- 写回只使用 JSON Merge Patch，只修改 gateway 自有 Secret 字段；初始读取和 410 relist 采用单对象 GET，因此 RBAC 最小权限为 `get/watch/patch`，不授予 `list/update/create/delete`。若未来改为 collection list relist，必须另行记录必要性并扩大权限。
- `llm-gateway-secrets` 明确拥有 `upstream-base-url`、`upstream-api-key` 和 `admin-token` 三类字段；`PUT /admin/config` 只允许更新前两者，不允许通过已认证管理面修改 `admin-token`。`admin-token` 作为 `bootstrap-secrets.sh` 的第三个必填键在集群侧创建，轮换走集群侧 Secret patch，并由 watch 应用于后续管理请求。
- admin API 更新与外部 Secret 修改以 Secret 成功写入顺序为准；不得使用本地时间判断 last-write-wins。冲突、失败和 gateway 自己的 watch echo 必须可观测且不泄露敏感值。
- “stdlib-only”只约束 gateway 二进制的依赖闭包，不修改 ADR 0001 中 control-plane 使用 client-go 的决定。gateway 的依赖检查必须以目标二进制的 `go list -deps` 结果为准。

### 部署、网络与迁移

- 保留稳定的 `gateway:8080` Service 名；管理面使用独立 ClusterIP Service。数据面和管理面 ingress 均需显式限制来源；v2 egress 必须显式允许 kube-apiserver:443，采用 k3s 集群实际可达的 Kubernetes Service/endpoint/node 形式，并与 RBAC 一起评审。
- 数据面和管理面都配置明确的 ingress NetworkPolicy；数据面不新增 per-worker token，NetworkPolicy 是主要的集群内访问边界。
- 先部署 v2 验证对象，与旧 nginx 并行完成转发、热载、Pod 重启、RBAC 和回退验证；之后再切换稳定 Service。
- `deploy/baseline/` 的旧 nginx 配置不在单元 A 中顺手改写；稳定切换必须安排 baseline 回归。切换 v2 时同步迁移 v2 探针和验证脚本从旧 `/health` 到 `:8081/healthz`，旧 nginx 基线在切换前保留原 `/health` 语义。

## 理由

- 选项 A 是唯一同时满足自研 Go 网关、双监听、管理 API、Secret 热载和稳定 worker 入口的方案。数据面对错误方法返回 404 是白名单代理的有意语义，不要求与 control-plane 的 405 约定统一。
- origin-only 校验直接复用当前 nginx 的路径原样透传语义，避免在没有真实需求时引入 base path 拼接和线上 Secret 迁移。
- atomic snapshot 同时解决 key/URL 半更新和在途 SSE 请求语义不稳定的问题。
- 启动 fail-closed 与运行期 last-known-good 分离了“无法安全启动”和“配置源暂时故障”两个不同故障面，避免一次 Secret 删除或 watch 短故障把已有可用流量全部打断；同时通过 degraded/persistence 状态避免静默掩盖问题。
- 独立 gateway 的 stdlib-only carve-out 保持镜像和依赖边界，同时不否定 control-plane 使用 client-go 的原有架构选择。
- 独立管理 Service、Bearer 和 ingress NetworkPolicy 形成纵深防御；由于数据面仍无 per-worker token，NetworkPolicy 不能省略。网关新增访问 kube-apiserver:443 的 egress 后，必须同时验证 egress 拒绝时 watch 失败的反例，避免将 RBAC 错误与网络错误混淆。
- 300 秒无字节空闲超时继承现有 nginx 的资源治理语义，同时不对正常长思考流设置总时长上限。由于标准库 Transport 没有 response-body idle timeout 旋钮，idle watchdog 必须通过可注入参数、时钟和 body wrapper/timer 自行实现。

## 代价 / 风险

### 正向影响

- worker 继续使用稳定的 `gateway:8080`，无需修改现有模型 provider 配置。
- 上游 key 仍只存在于 gateway 进程和集群 Secret 中，worker 与 agent-runtime 不持有真实 key。
- key/URL 可通过管理 API 与 Secret watch 热载，在途请求保持旧快照，减少轮换期间的请求抖动。
- 管理面能表达配置 generation、健康缓存和 Secret 持久化状态，运维不必仅依赖 Pod 日志。
- Go gateway 可以独立于 control-plane 发布和回退。

### 负向影响与接受的风险

- gateway 需要自行维护 Kubernetes REST watch、relist、patch、resourceVersion 冲突和 token 轮换逻辑；需要使用 httptest 与真实 k3s 双重验证。
- 运行期 Secret 删除不立即撤销内存 key；这提高可用性，但删除 Secret 不再是紧急停流手段。
- 数据面没有 per-worker token；若 ingress NetworkPolicy 配置过宽，集群内其他工作负载可能调用数据面。
- streaming idle timeout 与客户端取消、上游断流之间存在边界，需要监控连接数量和空闲时长。
- gateway 二进制与 Kubernetes API 语义存在依赖；API watch 事件类型、resourceVersion 或认证投影机制变化时需要重新评估。kube-apiserver egress、RBAC 权限和 ServiceAccount token 投影必须纳入同一故障排查面。

### 迁移 / 运营影响

- 迁移采用“v2 并行验证 → 稳定 Service 切换 → baseline 回归”的路径，旧 nginx 作为回退路径保留到 v2 验收结束。
- 新增 gateway admin Service、ServiceAccount、Role、RoleBinding，以及 `llm-gateway-secrets` 的 `admin-token` 第三个必填键；`bootstrap-secrets.sh` 负责集群侧创建，不提交真实值。部署同时新增 ingress/egress NetworkPolicy，其中 egress 放行 kube-apiserver:443，RBAC 默认仅授予 get/watch/patch。探针和验证脚本迁移到 `:8081/healthz`；旧 nginx 基线在切换前仍保留 `/health`。
- 需要监控 gateway 进程存活、readiness、上游 header timeout、stream idle timeout、活跃流数、watch 重连、Secret patch 失败、配置 generation 和 persistence 状态。
- 需要在发布前验证：Secret live patch 无 rollout restart 即生效、Pod 重启后从 Secret 恢复、旧 nginx 可回退、worker 的现有 /v1 调用不变。
- 紧急停流操作不能依赖删除 Secret，应使用明确的 deployment/network/break-glass 运维动作。

## 何时重新评估

- upstream 确实出现必须支持 path 前缀的部署形态；此时新增契约并评估是否 supersede origin-only 约束。
- 需要用 Secret 删除立即撤销 key，或出现密钥泄露应急要求；需要新增明确的 revoke/disable 语义。
- gateway 的 watch/patch 维护成本、断线率或 API 兼容问题明显高于 client-go 带来的依赖成本。
- streaming idle timeout 导致正常长思考流频繁中断，或大量连接长期占用资源；根据观测调整策略而不是添加总时长上限。
- 需要 per-worker 数据面认证、跨 namespace gateway 访问或 gateway 多副本一致配置。
- 上游 POST 重复执行、SSE 首字节延迟或资源占用出现无法接受的生产问题。
- control-plane 与 gateway 的 HTTP 契约边界发生合并需求，导致独立的 `openapi/gateway.yaml` 不再足够。

## 证据与关联

- Issue #66：M1-a 网关 v2 的公开对齐范围、验收标准和迁移边界。
- `docs/adr/0001-go-migration.md`：control-plane 使用 client-go 的既有技术栈决策，以及本 ADR 对 gateway 二进制的范围限定。
- `docs/adr/0002-worker-runtime-appserver-topology.md`：worker 部署拓扑中“LLM 网关部署为独立决策”的现有边界。
- `deploy/baseline/nginx.conf.template`：现有路径透传、SSE、32 MiB body limit、Bearer 注入和 300 秒代理读空闲超时基线。
- `deploy/baseline/manifests/llm-gateway.yaml`：现有 gateway Deployment、Service 和 egress 网络策略。
- `deploy/baseline/manifests/llm-gateway-secrets.yaml.example`：origin-only upstream URL 与现有 Secret 字段基线。
- `deploy/baseline/config/codex-config.toml`：worker 通过 `gateway:8080/v1` 访问且不要求 OpenAI auth 的现有契约。
- `openapi/gateway.yaml`：本 ADR 决定新增的 gateway 管理 API 契约真源（随实现 PR 产出）。
