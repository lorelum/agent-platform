# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 设计

CP 独立 vhost mux 按严格 Host 形态提取 `ctr-<hex12>`，再代理对应 worker Service :6767。不维护自有路由表、不调用 DNS 提供者 API；非法 Host 在拨号前返回 404，避免任意目标代理。

hostname 派生与 vhost 校验共用环境领域的 `PaseoHostnamePrefix`。当前域、TLS 和入口见 [ADR 0015](./0015-rke2-internal-exposure-and-upstream.md)；Paseo hostnames 按原生初始化规则生成，不以 reconcile 覆盖已有用户数据。

Service DNS 是路由事实：release 无后端可用，wake 恢复后可连接；purge 删除 Service。NXDOMAIN 返回 404，连接失败返回 502；不将这些结果当作原生会话终态。代理保持 Host 和 WebSocket Upgrade，Paseo 自身认证仍是最终门禁。

## 理由与风险

资源生命周期天然决定路由，无第二套路由同步和僵尸记录。CP 同时是交互代理数据面，重启会中断连接，不承诺活动任务或客户端无损恢复。实现见 `internal/adapters/httpapi/paseo_vhost.go`。
