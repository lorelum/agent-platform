# ADR 0004: 网关 HTTPS 上游与出向安全

- **状态**：Accepted

## 设计

公网 HTTPS 上游仅允许 443；显式 `:443` 与省略端口规范化等价。URL 保持 origin-only，拒绝 IPv6 literal、私网/环回/链路本地/组播等非公网 HTTPS IPv4 literal。集群 HTTP 的独立准入矩阵见 [ADR 0028](./0028-cluster-http-upstreams.md)，不通过 HTTPS 规则放开任意私网。

NetworkPolicy 的公网出向为 IPv4 TCP 443，排除私网、链路本地和环回网段；DNS、Kubernetes API 与集群 HTTP 另有明确规则。配置合法不证明实际可达：DNS 可解析到被网络策略拒绝的地址，目标本身也可故障。

## 理由与风险

直接 HTTPS 支持在不改部署规则的情况下切换公网原生协议上游；逐 provider IP 白名单不能稳定适配 CDN。代价是持有管理权限者可将真实 key 发往恶意合法 origin。独立管理鉴权、最小出向和非敏感 host/key 指纹/generation 审计降低风险，不消除该管理信任。

只读 rootfs、无 shell 或容器降权不能阻止管理面主动改变密钥发送目标。IPv6 和非 443 HTTPS 不在当前支持范围。准入代码以 `internal/gateway/` 为准，实际连接边界以 infra-gitops 的网关 NetworkPolicy 为准；两者均不能用静态文档替代现场可达性证据。
