# ADR 0009: paseo 暴露面入口切 Traefik——cloudflared/tunnel 全线退役

- **状态**：Accepted（方案经 Issue #139 对齐，实现随 #139 PR 合入）；命名与证书决策已被 [ADR 0012](./0012-paseo-exposure-first-level.md) 取代（一级化 + 橙云）；0012 连同本决策的入口接线（公网 443 标准 Ingress + 手动证书）已被 [ADR 0015](./0015-rke2-internal-exposure-and-upstream.md) 取代（集群私有域 IngressRoute + cert-manager）——vhost 分发核心继续有效
- **日期**：2026-09-16
- **决策者**：jianghan（Issue #139：入口重决策 + 命名拍板；两待确认项拍板——Traefik 集群内接线 / 老线一并退役）
- **关联**：Issue #139（设计与验收）、Issue #127 / PR #130（前身方案与 vhost 实现）、ADR 0007（被取代入口层；其 vhost 分发核心由本决策延用）、ADR 0008（control-plane 常驻化——paseo-router selector 接线）、`deploy/baseline/manifests/paseo-ingress.yaml`、`internal/http/paseo_vhost.go`
- **取代**：ADR 0007 的**入口层**（cloudflared tunnel 承载，含其实施形态 A/B 注记随 tunnel 退役消亡）；0007 的 vhost 分发、hostnames 派生、hex12 校验与生命周期语义继续有效

## 背景

### 问题

ADR 0007 落地后公网入口 = cloudflared tunnel（生产为 B 形态：老 remotely-managed tunnel + CF 面板通配规则 `*.lorelum.com → paseo-router:8091` + zone 既有 `*` A 记录）。三项决策依据变化使其不再成立：

1. **Traefik 常驻在服务**：k3s 自带 Traefik v3.7.8（443 已开、既有服务在用、证书手管模式现成）——tunnel 的三个卖点（免开端口/免证书/藏 IP）在本环境全部不成立，tunnel 层实为多付一跳 + 多一组组件（cloudflared Deployment + tunnel credentials）；
2. **一级通配 catch-all 不可接受**：所有未显式定义子域的流量进 tunnel → vhost 404（扫描直达 CP 进程；新子域忘建显式记录表现为静默 404 而非 NXDOMAIN）；且 B 形态实测**通配规则遮蔽同 tunnel 显式规则**（老线 `paseo-1` 被遮蔽退役）。决策人要求 zone 根不被通配承载、走 A 记录；
3. 已有 Cloudflare DNS edit 权限 token——DNS-01 证书门槛已消。

### 约束与决策驱动

- 既有 Traefik 服务与全局配置不动（只加一条路由 + 一张证书）；接线形态随集群既有风格（标准 Ingress，非 IngressRoute CRD）；
- `*.lorelum.com` 通配证书不覆盖二级——新入口域名单签 `*.worker.lorelum.com`；
- 密钥红线：CF DNS token 仅宿主侧 certbot 使用，不入库不入集群；
- #130 的 vhost 分发器 / hostnames 派生 / hex12 校验 / golden 资产零改动（切换 = env 值变更 + 注释纠偏）。

## 考虑的选项

### 选项 A：维持 tunnel 入口（ADR 0007 现状）

- 否决：见背景三项依据变化；catch-all 面与遮蔽限制是结构性的，无修补手段。

### 选项 B：tunnel 线内修补（ACM 付费覆盖二级通配 / 上传自定义证书）

- 否决：月费或证书上传运维，只为保留一个本环境不需要的 tunnel 层。

### 选项 C：入口切 k3s Traefik + 二级通配 A 记录（选定）

- 方案：`*.worker.lorelum.com A <LB IP>`（灰云直连）→ Traefik 443（TLS 终止，手动 certbot DNS-01 证书 Secret）→ 一条通配 Ingress → paseo-router → CP vhost（不变）。

## 决策

1. **数据面**：`手机 → DNS(*.worker.lorelum.com, A, 灰云) → Traefik 443 → Ingress(通配 host → paseo-router:8091) → CP vhost → ctr-<hex12>.agents.svc:6767`。443 非新增端口（Traefik 常驻），攻击面沿用既有 Traefik 暴露面；PASEO_PASSWORD 最终门禁不变。
2. **命名**：第二级 `worker` = 用途总称（稳定域名资产，不绑工具）；首段 `paseo-` = 工具标注（保留 → vhost `^paseo-[0-9a-f]{12}\.` 校验与派生零改动）。hostname = `paseo-<hex12>.worker.lorelum.com`，CP 仅 `CONTROL_PLANE_PASEO_DOMAIN_SUFFIX` 值变更。
3. **接线形态**：标准 Ingress（traefik class）+ host `*.worker.lorelum.com`——v3 语法（Traefik 3.7.8 默认，无 ruleSyntax 覆盖）下 Host 匹配器**原生支持** `*.` 单标签通配（官方建议优先于 HostRegexp：可挂 TLS option 且更高效；单标签语义与 hex12 形态吻合）；hex12 白名单在 vhost 层为最终门禁。
4. **证书**：手动 certbot DNS-01（与既有 `tls-lorelum-com` 同法，90 天手动续期）→ Secret `tls-worker-lorelum-com`；不引入 cert-manager（集群未部署，新增组件不值）。
5. **cloudflared 全线退役**：删 CF 面板规则（先 `paseo-1` 显式、后通配——避免遮蔽解除令老线复活）+ zone `*` A 记录 + 老 tunnel + `cloudflared` Deployment 与全部仓库 manifest；`happy-secrets` 的 `tunnel-token` 键退出必需集。
6. **存量语义**：hostnames 首启派生不回写（0007 决策 4 延用）——切换前创建的容器白名单固化老域名，须 purge 重建或手改 PVC 内 config；切换窗口前置清理存量测试容器。

## 后果

### 正面

- zone 根一级通配承载撤销：catch-all 面缩到 `*.worker` 子树，未定义子域恢复 NXDOMAIN；遮蔽限制随 tunnel 退役消亡；
- 少一跳（CF 边缘→cloudflared）、少一组组件与凭证（cloudflared Deployment、tunnel token 依赖链）；
- vhost 分发核心（0007）零改动沿用，golden/测试资产不动。

### 负面与接受的代价

- 手机直连 VPS（不过 CF 边缘）：可用性由 VPS 直达性决定（既有 Traefik 服务已验证）；失去 CF 边缘防护与 IP 遮蔽（本就未实际受益）；
- 证书 90 天手动续期（与既有 tls-lorelum-com 同负担，运维日历新增一项）；
- CP 仍为数据面组件（重启闪断几秒，0008 Recreate 语义不变）。

### 二期演进

paseo-relay（E2E + 零入站）定位不变（0007）；若引入则本 Ingress 承载的手机 direct 通道与之并存过渡。

## 验证

- 仓库侧门禁：`go build ./cmd/... && go vet ./... && go test ./...` 全绿（预期零逻辑 diff，仅注释纠偏）；scan-secrets 零发现；
- live（merge 后按 issue #139 清单）：`*.worker` A 生效、两 worker 两子域并发稳定、release 502 隔离、purge 立即断、手机实发；面板通配规则与 `*` A 记录删除后未定义子域恢复 NXDOMAIN。
