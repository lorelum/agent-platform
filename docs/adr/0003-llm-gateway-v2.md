# ADR 0003: 独立网关、配置快照与 Secret 边界

- **状态**：Accepted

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

## 理由与真源

不可变快照避免 key/URL 半更新；运行期 last-known-good 将配置源暂时故障与无法安全启动分开。独立服务避免 CP 成为推理数据面与依赖中心。

HTTP 契约为 `contracts/http/gateway.yaml`；实现为 `internal/gateway/`；静态部署归 infra-gitops，见 [ADR 0016](./0016-static-plane-into-gitops.md)。
