# ADR 0028: 网关集群内 HTTP 上游开放 Service DNS、ClusterIP 与 80/3000

- **状态**：Accepted

## 背景

集群 HTTP 上游需覆盖 Service DNS、ClusterIP 与常用端口，同时限制密钥发送目标；配置准入不等于实际可达。

Service 的端口可能经 DNAT 映射为不同 targetPort，DNS 也只提供名称与解析，不提供后端信任。URL 校验负责允许的引用形态，NetworkPolicy 负责实际连接集合，两者需要配套但不能互相证明。

## 决策

1. HTTP 仅接受 Kubernetes Service DNS（`*.svc` 或 `*.svc.cluster.local`）或 `GATEWAY_CLUSTER_SERVICE_CIDRS` 内的 IPv4 ClusterIP。
2. HTTP 端口只允许 80/3000；无端口与 `:80` 等价，统一规范化为裸 host。
3. NetworkPolicy 允许所有 namespace 的 targetPort 80/3000；Service 端口映射到其他 targetPort 不在本次范围。
4. 以下边界不变：origin-only；公网 HTTPS 仅 443；IPv6 拒绝；非集群私网、环回、链路本地 literal 拒绝。
5. Service CIDR 是部署事实，由 `GATEWAY_CLUSTER_SERVICE_CIDRS` 注入，以部署库与实际集群配置为准。

## 替代方案与取舍

- **固定单个内部服务**：出向最窄，但每个真实服务接入都需要发布网络规则。
- **允许所有私网 HTTP 地址和端口**：配置方便，却扩大持有真实 key 的网关对节点、宿主与其他内网目标的访问。
- **Service DNS/显式 Service CIDR + 固定端口矩阵**：采用。在配置灵活性与出向面之间取有限集合，接受管理员仍需确认目标信任、CIDR 和 targetPort。

## 理由

集群内 Service 的稳定标识是 DNS 名或 Service CIDR 内 ClusterIP，而不是任意私网地址。URL 校验限制名称/IP 与入口端口，NetworkPolicy 限制实际连接的 DNAT 后 targetPort；DNS 名称形态不证明后端身份，CIDR 包含关系也不证明 IP 已分配给 Service。两层约束互补，不代表相等的可达集合。

## 代价 / 风险

### 正向影响

- 集群 Service 可用 DNS 名、ClusterIP、80/3000 和无端口形式配置。
- host 统一为小写并去掉 DNS 尾点；无端口与 `:80` 有统一规范形，组冲突比较对历史非规范地址使用相同规则。
- 公网 HTTPS、origin-only 和 IPv4-only 行为保持稳定。

### 负向影响与接受的风险

- 所有 namespace 中 targetPort 为 80/3000 的 Pod 都进入网关可达集合，必须只配置受信任目标。
- 由于 NetworkPolicy 按 DNAT 后端口匹配，Service 的 80/3000 若映射到其他 targetPort 仍不可用。
- Service DNS 形态不构成后端信任证明；误配或不可信后端可能收到真实上游 key 和请求内容，实际连接仍依赖 NetworkPolicy 限制。
- Service CIDR 配置错误会扩大或阻断 ClusterIP 准入；非法 CIDR 必须启动失败。

### 迁移 / 运营影响

- 网关镜像、CIDR 配置和 egress NetworkPolicy 必须配套。部署前审计所有协议生效槽及预置组 URL，不输出 key；只接受完整 Service DNS 或允许 CIDR 内的 ClusterIP，不接受短名或自定义域名。非法生效槽阻断启动，非法预置组被列表过滤并拒绝激活。
- 上游组改名原样搬迁 Secret 值；合法 URL 的响应使用统一规范形，存量非法 URL 保留原值但不进入有效组列表。
- 核对 Service CIDR 与集群一致；`0.0.0.0/0` 等过宽值会扩大准入，语法校验不代替部署审核。分别验 DNS/ClusterIP 的 80/3000、公网 HTTPS 443、私网拒绝和 DNAT 后端口限制；回退须重新核对实际 URL 与网络矩阵。

## 证据与关联

- Issue #300：需求、边界与验收。
- `internal/gateway/snapshot.go`：上游矩阵校验与 HTTP 80 规范化。
- `cmd/llm-gateway/main.go`：`GATEWAY_CLUSTER_SERVICE_CIDRS` fail-closed 解析。
- `contracts/http/gateway.yaml`、`contracts/http/control-plane.yaml`：管理面契约描述。
- infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`：all-namespace targetPort 80/3000 egress 规则。
