# ADR 0007: Paseo vhost 分发与资源生命周期

- **状态**：Accepted

## 背景与约束

每个 worker 都需要稳定的原生客户端地址，但按 worker 创建独立 DNS 记录、Ingress 和平台路由表会复制生命周期状态。创建、释放和删除都必须与外部路由同步，增加残留入口与错误目标的风险。

hostname 必须由受控环境 ID 派生，不能把任意 Host 拼接为上游地址。入口匹配、CP 分发和原生白名单应使用相同命名规则；网络可达不取代 Paseo 自身认证。

## 设计

CP 独立 vhost mux 按严格 Host 形态提取 `ctr-<hex12>` 并读取实例已受理的固定组合。standalone 指向对应 worker Service `:6767`，`remote-v1` 指向单一 Central 的公开服务端口。分发保留 Host 和 WebSocket Upgrade。已释放或处于维护中的实例拒绝接入，写者交接期间拒绝签发授权。域、TLS 和入口见 [ADR 0015](./0015-rke2-internal-exposure-and-upstream.md)。

Central 通过专用 HTTPS/mTLS 向 CP 申请和续期短租约。会话准入校验实例的独立密码。会话、调度和 Hub 授权均核对有效账号、固定组合和实际 Ready Pod，并绑定 worker、Pod UID、原 `serverId`、证书指纹和到期时间。Central 与 resident 执行端使用独立 mTLS 信任。CP 在已鉴权的运维调用中，通过独立 IPC 向同一 Pod 交付短期维护授权。各用途见 [Paseo worker link](../../contracts/http/paseo-worker-link.yaml)。

Central 在有效的调度授权期间运行该 Host 的定时任务，客户端可以离线。调度授权限于定时任务所需权限，任务和运行记录留在原卷。Released 实例由用户显式 Wake 后重新取得调度授权。见 [#442](https://github.com/lorelum/agent-platform/issues/442)。

Hub 由用户逐 Host 注册。Resident 复用原卷中的 Hub 注册与身份，并持有到 Hub 的出站连接。Central 在该 Host 的独立 `hub.execute` 授权有效期间处理 Hub 事件。凭据与注册状态归 resident，CP 负责准入和续期。Release 或撤权后关闭 Hub 会话，保留用来恢复连接的注册记录。Relay 配对限 standalone。

模式切换需要独立确认。CP 固定目标后撤回旧目标的准入和续期权限。Deployment 以 `Recreate` 完成单写者交接。替换进程复用原卷、域名与身份。新 Pod 通过绑定和就绪检查后恢复准入。显式回退使用实例保存的 standalone 组合。存量 `central-v1` 进入维护状态，发布前须在旧控制面显式回退。迁移验收须在隔离环境验证历史数据兼容性，见 [#442](https://github.com/lorelum/agent-platform/issues/442)。

## 理由与风险

复用环境登记与资源观察可以省去逐实例 DNS、Ingress 和额外的路由表。短租约和 Pod 绑定限制网络分区、账号撤权或实例替换后的授权存活时间。Central 处理交互，CP 管理显式资源生命周期。代理重启或替换会中断连接，身份与数据保留条件见 [ADR 0026](./0026-paseo-identity-secret.md)。

## 后果与重新评估条件

域名、证书或私有网络变化不应顺带改变分发标识和资源所有权。原生 hostname 白名单已保存在用户状态中，改入口不能假定所有实例会自动采用新域名。需要移除 CP 数据面或更强连接可用性时，应整体评估代理拓扑，而非并行增加另一张路由表。
