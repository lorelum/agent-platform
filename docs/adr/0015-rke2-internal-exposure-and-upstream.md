# ADR 0015: RKE2 私有暴露面与证书

- **状态**：Accepted

## 设计

Paseo hostname 为 `ctr-<hex12>.agent.internal.lorelum.com`，与环境 ID/对象名保持同形。CP 派生与 vhost 校验共用前缀常量；不接受任意 Host 作为代理目标。

静态入口由 infra-gitops 管理：Traefik IngressRoute 使用私有 `websecureinternal` 加密入口、`agents` 命名空间的 internal TLSOption，最低 TLS 1.2；不复用公网 mTLS default。专属 `*.agent.internal.lorelum.com` 通配证书由 cert-manager/ClusterIssuer DNS-01 管理，不另建同域 `*.internal.lorelum.com` 通配证书。

## 理由与边界

复用集群私有 DNS、Traefik 与自动续期，避免平台维护公网代理或手动证书。客户端需要私有网络和相应 DNS 解析，文档不证明设备或实际运行时已连通。入口 YAML、entrypoint 与 DNS 实态以 infra-gitops 为真源。

网关 URL/出向是独立边界，不由 Paseo 入口推导；当前 HTTP Service DNS、ClusterIP、80/3000 矩阵见 [ADR 0028](./0028-cluster-http-upstreams.md)，公网 HTTPS 见 [ADR 0004](./0004-gateway-https-upstream-egress.md)。
