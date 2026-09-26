# ADR 0012: paseo 暴露面一级化——CF 橙云复用 * 通配，消除源站真 IP 暴露

- **状态**：Superseded by 0015（2026-09-26 RKE2 迁移：CF 橙云公网暴露线整体退役，暴露面切集群私有域 `*.agent.internal.lorelum.com`；原方案经 Issue #166 对齐，实现随 #166 PR 合入）
- **日期**：2026-09-19
- **决策者**：jianghan（Issue #166：命名一级化、橙云入口、证书复用拍板）
- **关联**：Issue #166（对齐与验收）、Issue #139 / ADR 0009（二级灰云线，被本决策部分取代）、ADR 0007（vhost 分发核心，继续有效）、`deploy/baseline/manifests/paseo-ingress.yaml`、`internal/http/paseo_vhost.go`、`internal/lifecycle/lifecycle.go`
- **取代**：ADR 0009 的**命名决策**（`paseo-<hex12>.worker.lorelum.com` 二级域）与**证书决策**（手签 `*.worker.lorelum.com` → `tls-worker-lorelum-com`）；0009 的 Traefik 入口形态、vhost 分发与 hex12 门禁核心不变（仅前缀与后缀变化）

## 背景

### 问题

0009 落地的暴露线 = `*.worker.lorelum.com` A 记录**灰云**（DNS only）→ LB 443 Traefik。灰云的固有代价：DNS 答案直接暴露源站真 IP——持续暴露于扫描面，且公共 DNS 历史留底。决策人要求消除。

### 为什么当初是灰云

不是选型偏好而是硬约束：CF Universal SSL（免费）边缘证书只覆盖 `lorelum.com` + `*.lorelum.com`（一级通配）；二级通配 `*.worker` 开橙云则 CF 边缘无匹配证书可呈，TLS 握手即失败。

### 转机（2026-09-19 live 实测，#166 前置核对）

1. zone 既有 `*` 通配记录（**橙云** A → LB 公网 IP）长期在用——notify 等服务无单独 DNS 记录、即经它工作：一级子域的「CF 边缘（Universal SSL）→ 回源 443 → Traefik」整链生产在线；
2. Traefik 供一级域名的证书 `tls-lorelum-com` SAN = `lorelum.com` + `*.lorelum.com`（openssl 实测）——新前缀直接被覆盖，零新签；
3. 全集群 Ingress 无 `*.lorelum.com` 通配 host（notify / headlamp-internal 等全部显式 host）：Traefik 优先级 = 规则串长度，显式恒胜通配——新增通配 router 与既有服务零冲突。

## 决策

1. **对外 hostname 一级化**：`worker-<hex12>.lorelum.com`。前缀 `paseo-` → `worker-`（paseo 是平台暂用工具，暴露面语义回归 worker；12 位 hex 与 zone 内任何显式记录结构性不撞）；域后缀 env **值**回退一级（键名 `CONTROL_PLANE_PASEO_DOMAIN_SUFFIX` 不变）
2. **入口 = CF 橙云复用既有 `*` 通配记录**：不新建、不改动任何 CF 记录。手机 → CF 边缘（Universal SSL 覆盖一级）→ 回源 Traefik 443
3. **Ingress host/tls 切一级**：host `*.lorelum.com`、证书复用 `tls-lorelum-com`（与 notify 等既有服务共用）；`apply.sh` 证书守卫对象同步
4. **二级灰云线整体退役**：删 `*.worker.lorelum.com` 灰云记录（真 IP 泄漏源，删除即达标）+ 删 Secret `tls-worker-lorelum-com`（退出 90 天续期清单）
5. **存量容器语义不变**：hostnames 白名单首启固化、reconcile 不回写——存量 worker 经 PVC config.json 域名改写 + pod 重建迁移（#139 已演练同款操作），手机侧重配对
6. **前缀单一真源**：lifecycle 导出 `PaseoHostnamePrefix` 常量，vhost 分发正则与白名单派生共用——分发面与派生面同形的约束固化到编译期，杜绝两处漂移

## 后果

- **正面**：源站真 IP 从 DNS 答案消失（橙云边缘承接，扫描面收敛）；证书少管一张（90 天续期清单 -1）；CF 面板零改动、迁移面小；后续可将 443 锁 CF IP 段（独立加固项，不在本决策内）
- **负面/风险**：大陆 → CF 免费版路由可能绕远（手机延迟回退风险，live 实测为准）；CF 免费版代理空闲超时约 100s（paseo WS 依赖 app 心跳，偶断自动重连）；回滚 = env + ingress 回滚（分钟级；CF 侧零改动故回滚零成本）
- **不变**：vhost 分发 / hex12 门禁 / 白名单派生机制（ADR 0007 核心）、worker 供给与生命周期语义（ADR 0006）、HTTP/IPC 契约

## 验证

- 单测：白名单派生前缀（`internal/lifecycle`）、vhost 新格式分发与旧格式拒绝（`internal/http`）、config 一级后缀正例（`internal/config`）
- live（#166 验收清单）：新容器经 `worker-<hex12>.lorelum.com` 橙云全链可用；存量 worker 白名单改写后可用；notify 等既有 Ingress 服务行为不变（反向）；灰云记录与 `tls-worker-lorelum-com` 删除后新线不受影响（反向）
