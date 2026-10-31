# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 背景与约束

每个 worker 都需要稳定的原生客户端地址，但按 worker 创建独立 DNS 记录、Ingress 和平台路由表会复制生命周期状态。创建、释放和删除都必须与外部路由同步，增加残留入口与错误目标的风险。

hostname 必须由受控环境 ID 派生，不能把任意 Host 拼接为上游地址。入口匹配、CP 分发和原生白名单应使用相同命名规则；网络可达不取代 Paseo 自身认证。

## 设计

CP 独立 vhost mux 按严格 Host 形态提取 `ctr-<hex12>`，再代理对应 worker Service :6767。不维护自有路由表、不调用 DNS 提供者 API；非法 Host 在拨号前返回 404，避免任意目标代理。

hostname 派生与 vhost 校验共用环境领域的 `PaseoHostnamePrefix`。当前域、TLS 和入口见 [ADR 0015](./0015-rke2-internal-exposure-and-upstream.md)；Paseo hostnames 按原生初始化规则生成，不以 reconcile 覆盖已有用户数据。

Service DNS 是路由事实：release 无后端可用，wake 恢复后可连接；purge 删除 Service。NXDOMAIN 返回 404，连接失败返回 502；不将这些结果当作原生会话终态。代理保持 Host 和 WebSocket Upgrade，Paseo 自身认证仍是最终门禁。

## 替代方案与取舍

- **每 worker 独立 DNS/Ingress**：入口可直接落到 Service，但需要额外静态对象与生命周期同步。
- **CP 保存路由表**：可以表达任意映射，却与环境登记、Service DNS 构成重复真源。
- **严格 Host 派生 + Service DNS**：采用。利用资源本身表达路由存在性，接受 CP 成为交互代理数据面及其重启中断。

## 理由与风险

资源生命周期天然决定路由，无第二套路由同步和僵尸记录。CP 同时是交互代理数据面，重启会中断连接，不承诺活动任务或客户端无损恢复。实现见 `internal/adapters/httpapi/paseo_vhost.go`。

## 后果与重新评估条件

域名、证书或私有网络变化不应顺带改变分发标识和资源所有权。原生 hostname 白名单已保存在用户状态中，改入口不能假定所有实例会自动采用新域名。需要移除 CP 数据面或更强连接可用性时，应整体评估代理拓扑，而非并行增加另一张路由表。
