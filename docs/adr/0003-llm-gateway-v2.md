# ADR 0003: 独立网关、配置快照与 Secret 边界

- **状态**：Accepted

## 背景与约束

worker 需要稳定模型入口，但不应持有真实上游 key。上游地址、密钥和协议槽又需要独立管理、热更新及重启恢复，因此代理数据面、管理授权与凭据持久化必须有统一边界。

长流式调用可能跨越配置切换：不能让同一请求使用半更新的 URL/key，也不能把 Secret 暂时故障等同于必须终止所有已有调用。另一方面，启动时没有合法配置不能靠空值或旧环境变量降级。

## 替代方案与取舍

| 方案 | 收益 | 代价与结论 |
|---|---|---|
| 静态反向代理，改 Secret 后重启 | 组件成熟，运行机制少 | 无法同时提供当前管理写确认与运行期配置治理；轮换依赖进程重启 |
| 将代理并入 CP | 复用服务与 Kubernetes 客户端 | 编排面成为推理数据面，发布与故障相互耦合；不采用 |
| 独立 Go 网关与不可变快照 | 独立发布、集中凭据、明确在途语义 | 采用；自行维护最小 Secret watch/relist/patch 及流式边界 |

## 设计

`cmd/llm-gateway` 是独立 Go 服务：`:8080` 为受控网络的常驻数据入口，`:8082` 为临时执行授权入口，`:8081` 为 Bearer 管理面。三协议代理与发现见 [ADR 0022](./0022-client-neutral-gateway.md)，执行授权见 [ADR 0021](./0021-gateway-protocol-groups-execution-auth.md)。不做协议转换、base-path 拼接或推理 POST 自动重放。

上游 URL 是 origin-only：拒绝 path、query、fragment、userinfo。配置准入与网络限制见 [ADR 0004](./0004-gateway-https-upstream-egress.md)、[ADR 0028](./0028-cluster-http-upstreams.md)。请求捕获不可变快照，在途请求沿用该快照；三协议槽共用 generation。管理写采用 [ADR 0019](./0019-gateway-persist-first.md) 的 persist-first 确认。

## 安全与可用性

- 上游凭据的持久真源为集群 Secret；代理删除入站凭据，再注入所选协议的上游凭据。管理 token 与上游 key 分离；管理 API 不允许修改 admin token，不回显 key。
- `/healthz` 只表达进程和本地配置，不证明上游推理可用。模型发现失败不阻止合法配置保存或调用，不提供 health/probe 专用上游诊断 API。
- 启动缺合法配置失败关闭；运行时 Secret 删除、读取/watch 失败或非法内容不覆盖最近合法快照。删除 Secret 不等于立即撤销内存 key；紧急停流必须操作部署或网络边界。
- 默认请求体上限 32 MiB；header 等待 60s，响应体无总时长限制，但保留 300s 无字节空闲超时。客户端取消传播到上游，不重放 POST。
- Secret watch/relist 与写入使用最小 Kubernetes REST 实现，gateway 二进制保持标准库依赖闭包。每次请求/重连读取投影的 ServiceAccount token，410 重新读取单对象；RBAC 为指定 Secret 的 get/watch/patch，写入只改自有字段。
- 管理鉴权、数据/管理 ingress 和 kube-apiserver/DNS/上游 egress 必须配套；常驻入口没有第二层调用凭据。

## 配置一致性与依赖取舍

快照整体发布，避免分别更新 URL、key 和 generation。管理写必须按持久源确认后才报告成功，不能以先改内存、异步补写掩盖重启丢失；具体成功和未知语义由 ADR 0019 定义。

client-go 可提供更完整的 Kubernetes 客户端能力，但独立网关只需要指定 Secret 的有限操作。保持标准库依赖闭包的代价是显式维护 watch 事件、410 relist、投影 token 轮换和 RV 冲突；不能因追求小依赖而省掉这些必要语义。

origin-only 不支持带子路径的上游，却避免隐式拼接导致重复 `/v1`、路径丢失或不同客户端得到不同代理规则。真实需要子路径时应先改契约，不在代理中猜测修补。

## 理由与真源

不可变快照避免 key/URL 半更新；运行期 last-known-good 将配置源暂时故障与无法安全启动分开。独立服务避免 CP 成为推理数据面与依赖中心。

HTTP 契约为 `contracts/http/gateway.yaml`；实现为 `internal/gateway/`；静态部署归部署方的外部 GitOps 仓库，见 [ADR 0016](./0016-static-plane-into-gitops.md)。

## 运维后果与重新评估条件

Secret 删除不是紧急撤销内存 key 的办法，停流需使用部署或网络边界。RBAC、apiserver egress、投影认证和 watch 状态必须共同排查，合法配置也不能证明目标可达或推理兼容。

出现独立客户端撤销、多副本一致确认、必须支持的路径前缀，或可观测的 watch/流式资源问题时重新评估；不因增加一种 agent 就扩充网关端口或引入 agent 适配层。
