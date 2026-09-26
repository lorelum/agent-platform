# ADR 0007: worker 公网暴露面——中心通配 tunnel + control-plane vhost 分发

- **状态**：Accepted；入口层已被 [ADR 0009](./0009-paseo-ingress-traefik.md) 取代（cloudflared tunnel → Traefik，#139）——本 ADR 的 vhost 分发、hostnames 派生、hex12 校验与生命周期语义继续有效
- **日期**：2026-09-16
- **决策者**：维护者（Issue #127 初版 sidecar 方案 → 连接池否决 → 通配/vhost 方案拍板）
- **关联**：Issue #127（设计与验收）、Issue #122（发现 3：暴露面缺口实证）、ADR 0001（混合架构）、AP-06 原则（公网入口唯一走 Tunnel）、`internal/http/paseo_vhost.go`、`deploy/baseline/manifests/cloudflared-paseo.yaml`
- **取代**：无（tunnel 线由 ADR 0009 整体退役）

## 背景

### 问题

worker 供给面切到控制面（#110）后，手机 paseo 通道对 CP 供给的 worker **完全不可达**：公网入口是 baseline 遗留的 remotely-managed tunnel，CF 面板路由写死指向老静态 Service（`paseo-1.lorelum.com → codex-worker-1:6767`）；而控制面 Provision 只建 Deployment/Service/3 PVC/IPC Secret，无任何暴露面供给（#122 验收发现 3，daemon 零连接实证）。

### 约束与决策驱动

- **AP-06**：公网入口唯一走 Tunnel——直开 443/Traefik 类方案直接排除；
- **零 CF API 依赖**：不在供给链上调 Cloudflare API（token 管理、对账漂移面不可接受）；
- **cloudflared 边缘分发模型（硬约束）**：一条 tunnel 的多个 connector 是同质连接池，边缘按连接分发**不看 ingress 声明**（匹配在收到请求的实例本地）——per-worker sidecar 各持自己的 ingress 在多 worker 下随机 404，机制性不可行；
- **worker Deployment 模板稳定性**：golden 是供给面回归资产，不想为暴露面高频改动；
- **密钥红线**：仓库零明文，credentials 仅集群 Secret；
- **证书经济性**：Cloudflare Universal SSL 只覆盖一级通配（`*.lorelum.com`），二级通配需 ACM 付费。

## 考虑的选项

### 选项 A：per-worker cloudflared sidecar，各持自己的 ingress

- 否决：见上（连接池模型——单 worker 正常、多 worker 随机 404，WS 重连时好时坏的最阴险形态）。

### 选项 B：全量配置 sidecar（每个 sidecar 含所有 worker 的规则）

- 否决：任一 worker 增删触发全集群 ConfigMap 更新 + cloudflared 不热载需滚动——爆炸半径不可接受；且代理目标从 localhost 变 Service DNS，「不出 pod」优势消失。

### 选项 C：中心 cloudflared + 全量 ingress 表（reconcile 维护）

- 否决：每次增删 worker 改配置并重启 cloudflared = 全通道闪断；purge 到 reconcile 周期之间有僵尸路由；控制面需自维护一张路由表。

### 选项 D：中心 cloudflared + 一条通配 ingress + control-plane vhost 分发（选定）

- 方案：`*.lorelum.com → http://paseo-router:8091`（control-plane vhost）一条写死；vhost 按 Host 提取容器 ID → 校验 → 反代 `<cid>.<ns>.svc:6767`（kube-dns 请求时解析）。

## 决策

1. **数据面**：`手机 → CF 边缘(TLS) → 一条 locally-managed tunnel → 中心 cloudflared（集群内 Deployment）→ paseo-router Service（manual-Endpoints → 节点内网 IP:8091）→ CP vhost handler → worker Service:6767`。
2. **路由表 = kube-dns，零自维护路由状态**：新建 worker 零动作；wake 复活；release（Scale 0）= endpoints 空 = 502；purge 删 Service = 立即断。tunnel 配置一次写死永不变更。
3. **hostname 命名**：`paseo-<hex12>.<域>`（容器 ID = `ctr-`+12hex 的 hex 段）。一级通配（Universal SSL 覆盖、显式记录优先不劫持既有子域）；hex12 形态与既有显式记录 `paseo-1` 结构性不撞。vhost 校验恒为 `^paseo-[0-9a-f]{12}\.<域>$`，不匹配即 404 不拨号（防 SSRF；任意子域扫描流量同路径兜底）。
4. **daemon 白名单派生**：启用暴露面时 worker 投影的 `paseo-config.json` hostnames 派生 `[localhost, paseo-<hex12>.<域>]`（首启语义：存量 PVC 不回写，仅新建容器生效）。
5. **fail-closed 配置面**：`CONTROL_PLANE_PASEO_EXPOSURE_ENABLED` 启用即要求 K8s 配置齐全、域后缀合法、监听地址为具体节点内网 IP（禁 `0.0.0.0`/`[::]`/无 host——AP-06：该端口仅集群内 cloudflared 可达，公网入口唯一走 Tunnel）。
6. **错误分级**：DNS NXDOMAIN（Service 不存在/purge 后）→ 404；连接拒绝（released/endpoints 空）→ 502。
7. **独立端口独立 mux**：与 API 鉴权面分离；stdlib-only（`httputil.ReverseProxy` 原生 Upgrade 透传，`FlushInterval=-1` 保交互帧）；daemon 自带 PASEO_PASSWORD 为最终门禁。

### 实施形态（cloudflared 侧二选一，数据面等价）

- **A · 独立隧道（manifest 形态，决策 1 的原始描述）**：新建 locally-managed tunnel + DNS 通配 CNAME + `deploy/baseline/manifests/cloudflared-paseo.yaml`。
- **B · 复用既有隧道（面板规则形态，生产现行，live 验证）**：老 remotely-managed tunnel 不动，CF 面板加一条 Public Hostname 通配规则 `*.lorelum.com → http://paseo-router:8091`；无需新建 tunnel/credentials/DNS 记录（面板规则在 CF 边缘"认领"主机名，zone 既有 `*` A 记录承载解析）。
- ⚠️ B 实测限制：remotely-managed tunnel 的**通配规则会遮蔽同 tunnel 显式规则**（老线 `paseo-1` 即被遮蔽退役）；A 不受此影响（DNS 层显式记录优先于通配，机制不同）。A 的 manifest 保留为独立隧道/多集群场景备选（注：该 manifest 已随 tunnel 退役与静态面移库删除，此为决策时点记录）。

## 后果

### 正面

- worker 增删/wake/release/purge 的路由生命周期**全自动零维护**——比任何「配置维护型」方案少一个状态源（也少一类漂移事故）；
- worker Deployment 模板零改动（golden 零漂移）；不引入 CF API/token 依赖；零新增自研服务（分发器 ~100 行折进 control-plane，继承其测试纪律）；
- 与 control-plane 常驻化里程碑自然衔接（paseo-router 从 manual-Endpoints 切 selector 即可）。

### 负面与接受的代价

- **CP 成为手机通道数据面组件**：CP 重启 = 手机断几秒。host 形态期间二进制更新频繁会常触发；CP 本是系统单点，不新增风险类别，常驻化后收敛为发布频率；
- 一级通配 = zone 级 catch-all：未显式定义的子域流量进 tunnel → vhost 404（无害，但未来新子域忘建显式记录表现为静默 404 而非 NXDOMAIN，排障体验变化）；
- 双跳代理（cloudflared + ReverseProxy）对 WS/二进制帧的透传依赖 ReverseProxy 的 Upgrade 实现（Go ≥1.12 原生），paseo 大流量场景需 live 观测；
- 手机首连仍需手输 `paseo-<hex12>` 地址（统一入口/目录服务为独立后续）。

### 二期演进

paseo-relay（E2E 加密 + daemon 零入站的终局形态）与本方案不互斥——daemon 的 direct/relay 配置可并存过渡；其配对分发与控制面的集成为独立验证范围。

## 验证

- 单测：host 校验表驱动（12hex/前后缀/端口剥离/大小写）、Host 保真透传（daemon 白名单依赖）、WS Upgrade 端到端（101 + 升级后字节流双向）、错误分级（NXDOMAIN vs 拒绝）、派生（注入/采用名 no-op/形态意外 fail-closed）、config 校验（通配监听拒绝等八例）；
- live（实现 PR）：多 worker 并发（两 worker 两子域同时稳定、purge 一个不影响另一个）+ 手机实发——**已闭环（六判定全中：双 200 并发 / release 502 隔离 / wake 复活 / purge 404 隔离 / 手机实连 helloNew+activeConnections，接线为 B 形态；记录见 `docs/acceptance/m2.md`）**。
