# ADR 0015: RKE2 私有暴露面与证书

- **状态**：Accepted

## 背景与约束

动态 worker 需要可预测的访问地址，但平台没有向公网公开每个原生 daemon 的要求。入口应复用集群私有 DNS、Traefik 和 cert-manager，避免为同一访问路径再维护 tunnel、代理凭据或手工续期。

通配证书只覆盖匹配层级的名称。worker 标识需要在平台专属域下保持单标签形态，使 hostname 派生、严格 Host 校验与证书覆盖一致；不能将整个根域通配入口交给平台。

## 替代方案与取舍

| 方案 | 收益 | 代价与结论 |
|---|---|---|
| 公网直连或边缘代理 | 客户端无需私有网络 | 扩大公开访问面，并增加公网代理、证书与路由治理；不是当前访问边界 |
| 每 worker 独立域名与证书 | 可分别配置入口 | 与动态资源生命周期同步，签发和清理面扩大 |
| 平台专属私有域 + 通配证书 | 复用集群入口，一张证书覆盖动态标识 | 采用；依赖客户端私有网络、DNS 和集群证书控制器 |

## 设计

Paseo hostname 为 `ctr-<hex12>.agent.internal.lorelum.com`，与环境 ID/对象名保持同形。CP 派生与 vhost 校验共用前缀常量；不接受任意 Host 作为代理目标。

静态入口由 infra-gitops 管理：Traefik IngressRoute 使用私有 `websecureinternal` 加密入口、`agents` 命名空间的 internal TLSOption，最低 TLS 1.2；不复用公网 mTLS default。专属 `*.agent.internal.lorelum.com` 通配证书由 cert-manager/ClusterIssuer DNS-01 管理，不另建同域 `*.internal.lorelum.com` 通配证书。

中央接入不改变客户端入口。新增内网独立 mTLS 授权端口，仅由中央证书访问；中央通过独立 worker CA 验证每实例 Service DNS 证书，只在已受理组合核对一致时连接 :7771。NetworkPolicy 将 :7771 限于中央、:4600 限于 CP、legacy :6767 限于 worker-router 所在 CP；现有数据面转发和内部授权监听分离。签发 key 与 mTLS 信任材料是 infra-gitops 的 Secret 引用，不通过平台管理 token 转交。

## 理由与边界

复用集群私有 DNS、Traefik 与自动续期，避免平台维护公网代理或手动证书。客户端需要私有网络和相应 DNS 解析，文档不证明设备或实际运行时已连通。入口 YAML、entrypoint 与 DNS 实态以 infra-gitops 为真源。

网关 URL/出向是独立边界，不由 Paseo 入口推导；当前 HTTP Service DNS、ClusterIP、80/3000 矩阵见 [ADR 0028](./0028-cluster-http-upstreams.md)，公网 HTTPS 见 [ADR 0004](./0004-gateway-https-upstream-egress.md)。

## 运营后果与重新评估条件

私有入口不是 Paseo 认证的替代品，也不能证明手机已连通。DNS、证书 SAN、Traefik entrypoint、TLSOption、CP Host 规则及原生 hostname 白名单应逐层核对；改域名不能靠 reconcile 重写已有用户状态。

确需公网访问、跨网络客户端或新的域名层级时，应重新评估完整链路及证书覆盖，不恢复一条无人维护的旁路。集群变更也不能自动销毁仍可能服务其他业务的 DNS、入口或证书。
