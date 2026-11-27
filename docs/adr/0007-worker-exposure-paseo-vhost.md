# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 背景与约束

每个 worker 都需要稳定的原生客户端地址，但按 worker 创建独立 DNS 记录、Ingress 和平台路由表会复制生命周期状态。创建、释放和删除都必须与外部路由同步，增加残留入口与错误目标的风险。

hostname 必须由受控环境 ID 派生，不能把任意 Host 拼接为上游地址。入口匹配、CP 分发和原生白名单应使用相同命名规则；网络可达不取代 Paseo 自身认证。

## 设计

CP 独立 vhost mux 按严格 Host 形态提取 `ctr-<hex12>`。未配置中央时仍按原规则代理 worker Service :6767。启用中央后，vhost 与授权接口都从已受理组合和实际 Pod 派生选路；不维护自有路由表，不调用 DNS 提供者 API，非法或未知 Host 返回 404。

hostname 派生与 vhost 使用同一环境 ID 形态。当前域、TLS 和入口见 [ADR 0015](./0015-rke2-internal-exposure-and-upstream.md)；Paseo hostnames 按原生初始化规则生成，不以 reconcile 覆盖已有用户数据。

稳定旧组合仍代理 :6767；已受理的更新或回退尚未收敛时拒绝新连接，不回落旧路由。中央组合仅在观察到唯一 Ready、初始化完成且同 UID 的原生 link 身份后转向固定中央 Service。released/failed 和切换中返回 503，不隐式唤醒。分发器保持原 Host、WebSocket Upgrade 和响应流。

## 替代方案与取舍

- **每 worker 独立 DNS/Ingress**：入口可直接落到 Service，但需要额外静态对象与生命周期同步。
- **CP 保存路由表**：可以表达任意映射，却与环境登记、Service DNS 构成重复真源。
- **严格 Host 派生 + 受理/资源事实 + Service DNS**：采用。不复制路由状态，接受 CP 转发重启会中断已有连接。

## 理由与风险

资源生命周期天然决定路由，无第二套路由同步和僵尸记录。CP 同时是交互代理数据面，重启会中断连接，不承诺活动任务或客户端无损恢复。实现见 `internal/adapters/httpapi/paseo_vhost.go`。

## 后果与重新评估条件

域名、证书或私有网络变化不应顺带改变分发标识和资源所有权。原生 hostname 白名单已保存在用户状态中，改入口不能假定所有实例会自动采用新域名。需要移除 CP 数据面或更强连接可用性时，应整体评估代理拓扑，而非并行增加另一张路由表。
