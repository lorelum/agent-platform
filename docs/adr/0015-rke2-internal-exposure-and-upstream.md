# ADR 0015: RKE2 迁移——paseo 暴露面集群内网化与网关上游矩阵收口

- **状态**：Accepted（方案经 Issue #193 对齐 + 两轮评审修补定稿，实现随 #193 PR 合入）
- **日期**：2026-09-26
- **决策者**：jianghan（Issue #193：内网域/证书形态/上游矩阵/hostname 前缀/数据迁移方案 B 拍板）
- **关联**：Issue #193（对齐与验收）、lorelum/infra-gitops#6（集群侧前置）、lorelum/infra-clusters#1（节点凭据前置）、ADR 0007（vhost 分发核心，继续有效）、ADR 0003（网关形态与 Secret 热载，继续有效）
- **取代**：ADR 0012 全部（CF 橙云一级化暴露线整体退役）；ADR 0004 的 **http 上游矩阵**（决策 2 的 http literal 放行集合与决策 3 的 NP `:3000` ipBlock 形态、决策 6 的"http 主机白名单为部署事实"）——0004 的 https 矩阵、origin-only、审计、IPv4-only 全部不变

## 背景

### 问题

平台自 k3s 单节点 VPS 运行，两项部署事实随迁移 RKE2（core-01，Debian 13 单节点）失效：

1. **暴露面**：0012 的线 = CF 橙云（zone `*` 通配）→ k3s Traefik 443（`tls-lorelum-com`，1Panel 手动签发 90 天续期）。新集群入口形态完全不同：CoreDNS rewrite `*.internal.lorelum.com` → 私有 Traefik（`websecureinternal`，8444）——集群既有内网暴露设施，且手机端为浏览器 web app（https 页面加载），受 mixed content 约束必须加密入口
2. **网关上游**：0004 的 http 矩阵放行「节点 IP literal + `172.18.0.0/16` DNAT 网段」:3000——对应"中转站跑在节点上"的旧形态。迁移后中转站（newapi）已是集群内 Deployment（`infra-prod` ns，ClusterIP），节点 literal 形态失去部署对应物

### 集群侧约束（core-01 实态，迁移前体检核实）

- 集群治理（infra-gitops）明令禁止第二张 `*.internal.lorelum.com` 同域通配证书（Traefik 对相同通配的路由选择不可靠），并为 Agent 平台预留专属域 `*.agent.internal.lorelum.com`（「Agent 专属 Host」约定）
- CoreDNS rewrite 正则 `^.*\.internal\.lorelum\.com\.$` 天然覆盖多标签子域——`ctr-<hex12>.agent.internal...` 命中，零 DNS 变更
- 证书体系 = cert-manager + ClusterIssuer（LE DNS-01）：新增 Certificate 即自动签发 + 自动续期，无需任何手动 90 天流程

## 决策

1. **暴露面 = 集群私有域 `*.agent.internal.lorelum.com`**：入口 = IngressRoute（Traefik CRD，集群 internal 线统一形态）挂 `websecureinternal` entrypoint + Host 通配；仅加密入口，不建 http 路由（手机 web app 强制 wss，明文无消费者）；`agents` ns 自建 `TLSOption internal` 同款（minVersion TLS12，不可引用 kube-system 的公网线 default——那是 CF mTLS）
2. **证书 = cert-manager 单一源通配**：Certificate（`*.agent.internal.lorelum.com`，LE DNS-01）由 infra-gitops 侧登记、直接落 `agents` ns（当前唯一消费者，不引入投影机制）；自动签发 + 自动续期；**不得**复用/新签 `*.internal.lorelum.com`
3. **hostname 前缀 `worker-` → `ctr-`**：hostname = 容器 ID = k8s 对象名三合一（手机配对零转换：kubectl 看到的对象名即手机填的地址）；裸 hex12 不可行（DNS label 不得数字开头，hex12 首字符 10/16 概率为数字）；`PaseoHostnamePrefix` 单一真源机制不变（0012 决策 6 延续——vhost 分发正则与白名单派生共用常量）
4. **网关 http 上游矩阵收口**（取代 0004 对应条目）：http 仅**域名形态** + 显式 `:3000`（集群内中转 Service 语义）；**http IP literal 一律拒绝**（私网/公网/环回/原 DNAT 网段）——`LegacyNodeIP` 注入机制与 `GATEWAY_LEGACY_NODE_IP` env 退役；egress NP 的 `:3000` 规则由 `ipBlock(节点IP + 172.18/16)` 改为 `namespaceSelector(infra-prod) + podSelector(newapi)`（端口语义 = 目标 pod 端口，Service DNAT 后评估）；https 矩阵不变。**显式记录设计后果**：https 443 egress except 全部私网段 ⇒ 网关无法以 https 直连集群内 `10.42/10.43` 上游——集群内上游唯一通路 = http 域名 `:3000`
5. **CF 橙云线退役**（0012 整体取代）：平台不再消费 CF `*` 通配、`tls-lorelum-com` 与 1Panel 续期流程；老 k3s 集群退役清单另行评审（两者为既有服务共用设施，不随迁移处置）

## 理由

- 暴露面跟随集群既有设施（IngressRoute/internal entrypoint/rewrite 全是现成生产路径，零新增基础设施）；证书从"手动 90 天"变为全自动，删掉了整个续期运维项
- `ctr-` 前缀的改动窗口唯一：迁移 = 域名反正变更（方案 B 下 worker 全部重新供给、hostnames 自动按新前缀派生、手机本就重配对）；错过则需逐 worker 改 PVC 白名单
- http 矩阵收口是「校验即契约」的必然：NP 删除 ipBlock `:3000` 后，配置面若仍放行节点 literal 即与网络面错配（接受不可达目标）——两面向同源收口，而非留半边
- 手机链路依赖集群既有内网代理（REALITY）——设备侧按 `internal.lorelum.com` 后缀分流 + 远端解析是**未验证假设**，迁移 runbook 以随机域预检（预期 Traefik 404）为门禁

## 后果

- **正面**：暴露面收进集群网络边界（无公网入口、无源站 IP 概念）；证书全自动续期；hostname 三合一（配对/排障零心智转换）；网关矩阵两面向严格同源
- **负面/风险**：手机链路引入对集群内网代理链路的依赖（既有内网服务同款，但动态多标签域未实测——预检门禁兜底）；**回滚不对称**——DB 级干净回滚窗口截止于新集群 CP scale 1 之前（reconcile 会把 worker 行改写为 ctr- 域形态，反灌老集群无法被老暴露线服务），此后回滚 = fix-forward 或接受割接后写入丢失；网关上游在「新集群网关就位 → 上游切换」之间有设计内死窗（Secret 老值 × NP 新规则不匹配，上游不通属预期）
- **不变**：vhost 分发 / hex12 门禁 / 白名单派生机制（ADR 0007 核心）；网关双监听 / Secret watch 热载 / last-known-good（ADR 0003）；HTTP/IPC 契约；worker 供给与生命周期语义（ADR 0006）

## 验证

- 单测：ctr- hostname 派生与旧 `worker-`/`paseo-` 前缀 404（`internal/http` `internal/lifecycle`）、http literal 全拒 + 集群内域名 `:3000` 放行（`internal/gateway`）、多标签域后缀（`internal/config`）
- live（迁移 runbook 验收）：REALITY 随机域预检；IngressRoute 通配经私有 Traefik 全链；新供给 worker 的 `ctr-<hex12>.agent.internal.lorelum.com` 手机实连；网关经数据面 E2E 模型调用
