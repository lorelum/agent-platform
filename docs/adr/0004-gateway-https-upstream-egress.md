# ADR 0004: 网关直连 HTTPS 上游与 443 出向

- **状态**：Accepted（http 上游矩阵——决策 2 的 http literal 放行集合、决策 3 的 NP `:3000` ipBlock 形态与决策 6 的对应"不做"项——被 0015 部分取代，2026-09-26 RKE2 迁移收口；https 矩阵/origin-only/审计/IPv4-only 不变）
- **日期**：2026-09-09
- **决策者**：OutsrYingq
- **关联**：Issue #71、ADR 0003、`deploy/baseline/manifests/llm-gateway-v2.yaml`（NP 规则，已移库 infra-gitops `apps/prod/agents/`，ADR 0016）、`internal/gateway/snapshot.go`

## 背景

### 问题

ADR 0003 承诺：上游配置（baseURL/apiKey）经 Secret watch 热载，"换血对全部 worker 透明"。但 v2 落地时的 egress NetworkPolicy 只放行 节点:3000（new-api 中转）+ 节点:6443（apiserver）+ DNS。结果是配置面与网络面错配：`kubectl patch` 切换 baseURL 到任何外部 HTTPS 上游——配置校验通过、内存快照切换成功、persistence=synced——而数据面请求被 NP default-deny 拦死（504）。**热切换名存实亡**：实际只能在"同一个 ：3000 端口后面换中转"。

实际运营（2026-09-09 单日两次上游更换：配额耗尽 + 协议切换）证明上游会频繁更换，锁定单端口的姿态与热切换承诺冲突。

### 约束与决策驱动

- codex 仅支持 Responses 协议（`/v1/responses`），且 paseo tools 依赖该协议的完整工具语义——上游链路中的任何 responses→chat/completions 转换都会牺牲 tools（已实测踩坑）；中转层（new-api）的协议桥接能力不可依赖（Anthropic 协议 503 前例）
- 网关持有真实上游 API key：**baseURL 变更本质上是"密钥发送目标变更"**，出向面放宽直接扩大密钥外带面
- ADR 0003 的最小出向姿态是 D1-E 实测验证的安全决策，不应当无声放弃
- origin-only 校验（拒绝 path/query/userinfo）是 /v1/v1 事故的防线，不可为适配带前缀的中转站而引入 base-path 拼接

## 考虑的选项

### 选项 A：任意公网 HTTPS 直连（0.0.0.0/0:443 + except 私网）

- 方案：egress NP 增加 `0.0.0.0/0` TCP 443 规则（except RFC1918/link-local/loopback，覆盖 pod/service CIDR 与云 metadata）；同时把 URL 校验收紧成与 NP 冻结的同一矩阵——http 仅 `:3000`（legacy 回退）、https 仅默认 443（显式 `:443` 与省略规范化等价）
- 优点：热切换对任意 HTTPS /responses 上游真实可用；无协议转换，tools 语义零损失；保留 ：3000 即时回退
- 缺点 / 风险：出向面从两个精确目的地扩为任意公网 443；admin-token 泄露时可经 PUT baseURL 把真实 key 引向恶意 origin
- 迁移与回退：NP 规则删除即回到三规则姿态；上游回退 = patch 回 `http://<node>:3000`（热载秒级）

### 选项 B：逐 provider IP 白名单

- 方案：每次切换上游时把其解析出的 CIDR 加入 NP
- 优点：最小出向姿态保持
- 缺点 / 风险：CDN 轮换下脆断；每次换上游都要改 NP = 走 PR 流程——正是热切换要消除的痛点
- 迁移与回退：不适用（被否决）

### 选项 C：维持 :3000-only，一切上游经本地中转层

- 方案：NP 不动；provider 变更全部发生在本地中转（new-api 或未来转换层）的渠道配置里，网关 baseURL 永指 ：3000
- 优点：零仓库改动；出向姿态不变
- 缺点 / 风险：被中转层能力绑死（Anthropic 503 前例）；中转的协议转换牺牲 tools；与"网关独立于中转"的 ADR 0003 意图相悖
- 迁移与回退：不适用（被否决；本地协议转换层为另行立项的独立方向）

## 决策

采用**选项 A**，并把配置契约与网络契约冻结为同一矩阵：

1. **两类合法上游**：`http://<host>:3000`（legacy new-api 回退，NP :3000 规则保留）；`https://<host>`（= `https://<host>:443`，直连主路径）。显式 `:443` 与裸 host 等价：内存/GET 展示/幂等比较/watch 去重按规范形（裸 host），真变更触发的 Secret 写回一律写规范形；纯等价 PUT 幂等不触发写回，Secret 可保留 `:443` 原文——不为格式收敛单独 patch（避免无意义写回与 echo 循环）
2. **校验即契约**：`ValidateUpstreamOrigin` 强制**端口矩阵 + 地址类别矩阵**——端口：非 443 的 https（如 :8443）、外部明文 http（:80 或省略端口）在 PUT 与 Secret watch 两个入口直接拒绝，不得进入 synced；地址类别：IPv6 literal 一律拒绝（含 IPv4-mapped `::ffff:x` 表示，按文本形态判 IPv6）；https 的 IPv4 literal 须公网单播，私网/环回/链路本地/组播/未指定/广播一律拒绝（对应 NP except）；http 的 IPv4 literal 仅放行**注入的节点 IP**（manifest 经 Downward API `status.hostIP` 注入 `GATEWAY_LEGACY_NODE_IP`，与 NP `__NODE_IP__/32:3000` 同源；覆盖私网与公网 InternalIP 两种节点形态）与 `172.18.0.0/16`（NP :3000 规则的 DNAT 网段），其余 http literal（含公网非节点）拒绝。空 hostname（`http://:3000`）与 origin-only（path/query/fragment/userinfo 拒绝）不变。**矩阵边界**：域名解析出的实际目的 IP 由 NP 连接期强制——"公网域名解析到私网地址"是本矩阵明示的残留缺口（校验期无从判定），不得宣称"接受集合 = 运行时可达集合"
3. **NP 形态**：`0.0.0.0/0` TCP 443，except `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`169.254.0.0/16`、`127.0.0.0/8`；既有 DNS/:3000/:6443 规则不动
4. **审计**：上游配置每次生效变更输出非敏感日志（host + key 指纹 + generation，无任何明文密钥）
5. **IPv4-only**：当前单栈集群不承诺 IPv6 出向（不放行 ::/0）；校验期直接拒绝 IPv6 literal（含显式 `:443`），与网络面声明一致
6. **不做**：base-path 拼接；IPv6；逐 provider 白名单；广义 http 主机白名单（http literal 的允许集合固定为「注入的单个节点 IP + DNAT 网段」两个部署事实，不做可配置主机列表）

与 ADR 0003 的关系：本 ADR **更新 0003 中"出向面收敛于 node:3000/6443"的网络决策**，其余（Go 网关形态、双监听、Secret watch 热载、last-known-good、白名单代理）全部保留。

## 理由

- 三条硬约束里只有 A 同时满足"热切换真实可用"+"tools 零损失"+"不被中转层能力绑死"
- 配置面与网络面**同源冻结**（校验矩阵 = NP 规则，覆盖端口与静态可知的地址类别）从根上消除"accepted 但不可达"这类静默错配——错配残留面收窄到三类：合法矩阵内的目标本身故障（DNS 解析失败/TLS/上游 5xx，由请求级错误信封与 admin 健康面暴露）、域名解析到 NP except 段（连接期被拒，由 NP 语义兜底）、以及运维直接在集群侧写入矩阵外 Secret（与 PUT 同一校验入口拦截）
- 安全代价不隐藏而是定价：密钥外带面扩大是明示接受的残余风险，缓解措施（私网 except、审计日志、admin-token 独立与 Bearer 常量时间）降低被利用概率，不假装归零

## 代价 / 风险

### 正向影响

- baseURL/apiKey 热切换对任意公网 HTTPS /responses 上游真实可用（patch 秒级，零 PR 零重启）
- 摆脱 new-api 协议桥接能力上限；无转换路径保住 paseo tools
- :3000 保留为即时回退，上下游故障可双向快速切换

### 负向影响与接受的风险

- **密钥外带面扩大**（明示接受）：攻击者若持有 admin-token，可 PUT baseURL 指向恶意 HTTPS origin 令网关外带真实 key。distroless/无 shell/只读 rootfs/drop ALL 缓解的是容器被攻陷后的操作空间，**不是**此路径的根本缓解；根本缓解属长期方案（见"何时重新评估"）
- 非 443 自建 HTTPS 上游（如 :8443）不支持——矩阵明确排除，需要时另立决策
- IPv6-only 上游不可用（单栈集群声明）

### 迁移 / 运营影响

- 现网 baseURL 为 `http://<node>:3000`，节点 IP 经 Downward API 注入（hostIP = InternalIP）后天然符合新矩阵——**零迁移**（apply 后需确认 Pod 已读到 GATEWAY_LEGACY_NODE_IP，否则 bootstrap 默认值会被启动校验拒绝）
- static 本地冒烟源（`GATEWAY_SECRET_SOURCE=static`，显式选择）自动使用 Permissive 矩阵——localhost/httptest 随机端口上游是它的常态；k8s 源恒为生产矩阵，不存在把生产模式切到 Permissive 的 env
- 生产变更顺序强制：先 apply NP → 实测 443 可达 → 再 patch Secret（反向顺序会人为制造 504 窗口）
- `except` 语义依赖 CNI 实现（k3s/kube-router），上线时必须以探测用例实测（外部 443 通 + 私网 443 拒），不能只按 YAML 静态判断
- 回滚 = 删除 443 规则（NP 回三规则姿态）+ patch baseURL 回 :3000

## 何时重新评估

- 出现 per-worker token / 更细粒度出向需求时，评估 egress gateway / FQDN egress proxy 取代 `0.0.0.0/0:443`
- 上游 key 泄露事件或审计日志出现非预期 baseURL 变更时，立即收窄（回退本 ADR 或改白名单）
- 集群迁移到双栈网络时，重新决策 IPv6 出向
- 出现必须使用非 443 自建 HTTPS 上游的需求时，重开端口矩阵决策

## 证据与关联

- Issue #71（对齐与验收标准）
- ADR 0003（被本 ADR 更新网络决策的基线）
- `internal/gateway/snapshot.go`（URL 矩阵校验）、`deploy/baseline/manifests/llm-gateway-v2.yaml`（NP 规则；文件已移库 infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`，ADR 0016）
- D1-E egress 实测记录：Issue #66 comment（default-deny 生效证据）
