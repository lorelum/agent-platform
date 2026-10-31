# Architecture Decision Records (ADR)

本项目用 ADR 记录不可逆/高影响的架构决策（技术栈、部署形态、契约语义等），保证"为什么这么做"可追溯。

## 约定

- 每决策一个文件：`NNNN-short-title.md`（NNNN 从 0001 起）
- 采用 Nygard 格式：Status / Context / Decision / Consequences
- **不可变历史**：要改决策，写新 ADR supersede 旧 ADR，不改原文件结论
- ADR 随实现走正常 PR 流程（与代码一起 review、一起合入）
- Status 生命周期：Proposed → Accepted → (Deprecated | Superseded by NNNN)

## 索引

| 编号 | 决策 | 状态 |
|---|---|---|
| 0001 | [迁移 Go——混合架构（Go 编排面 + TS 会话面）](./0001-go-migration.md) | Accepted（2026-09-05 重写） |
| 0002 | [worker 内 agent-runtime 复用常驻 codex app-server 的部署拓扑](./0002-worker-runtime-appserver-topology.md) | Accepted（2026-09-08，S0 spike #63 验证） |
| 0003 | [llm-gateway v2 的数据面、管理面与 Secret 热载边界](./0003-llm-gateway-v2.md) | Accepted（2026-09-09，Issue #66 对齐）；管理写 memory-first / 异步确认被 0019 部分取代 |
| 0004 | [网关直连 HTTPS 上游与 443 出向](./0004-gateway-https-upstream-egress.md) | Accepted（2026-09-09，Issue #71 对齐；更新 0003 的出向面决策）；http 矩阵被 0015 / 0028 部分取代 |
| 0005 | [IPC 部署化——stdio/TCP 双传输、单活跃连接与通道健康分层](./0005-ipc-deploy-transport.md) | Accepted（2026-09-12，实现随 #87/#89 与 #88 PR 合入） |
| 0006 | [容器生命周期状态机——released 停算力、deleting 墓碑与迁移白名单](./0006-container-lifecycle-state-machine.md) | Accepted（2026-09-13，Issue #117 两轮拍板，实现随 #117 PR 合入）；决策点 4（deleting 墓碑）被 0013 取代；点 6/7（活动快照/idle 评估）被 0017 取代 |
| 0007 | [worker 公网暴露面——中心通配 tunnel + control-plane vhost 分发](./0007-worker-exposure-paseo-vhost.md) | Accepted（2026-09-16，Issue #127 复审重定位，实现随 #127 PR 合入）；入口层被 0009 取代 |
| 0008 | [control-plane 常驻化——集群内单副本 Deployment，host 形态退役为回滚包](./0008-control-plane-residency.md) | Accepted（2026-09-16，Issue #132 两轮拍板） |
| 0009 | [paseo 暴露面入口切 Traefik——cloudflared/tunnel 全线退役](./0009-paseo-ingress-traefik.md) | Accepted（2026-09-16，Issue #139 对齐，实现随 #139 PR 合入）；命名/证书决策被 0012 取代，入口接线被 0015 取代 |
| 0010 | [上游预置组与 profile 的引用式绑定——全局单上游、凭据不出 Secret](./0010-upstream-alias-preset-groups.md) | Accepted（2026-09-17，Issue #144 结论定稿 / #146 实现）；activate 异步写回承诺被 0019 部分取代；组维护方式与一处表述由 0011 修订；模型读取责任调整见 [#212](https://github.com/lorelum/agent-platform/issues/212) |
| 0011 | [预置上游组的自助管理——写路径的信任边界、创建编辑与改名语义](./0011-preset-upstream-group-self-service.md) | Accepted（2026-09-18，Issue #156 讨论定稿，实现随 #156 PR 合入）；2026-10-27 按 #328 更新创建、编辑及匹配语义；CP 读路径及双侧指纹说明已由 [#212](https://github.com/lorelum/agent-platform/issues/212) 调整 |
| 0012 | [paseo 暴露面一级化——CF 橙云复用 * 通配，消除源站真 IP 暴露](./0012-paseo-exposure-first-level.md) | Accepted（2026-09-19，Issue #166 对齐，实现随 #166 PR 合入）；被 0015 取代 |
| 0013 | [purge 真删容器行——deleting 从墓碑终态降为瞬态](./0013-purge-delete-container-row.md) | Accepted（2026-09-20，Issue #172 拍板；取代 0006 决策点 4） |
| 0014 | [catalog 激活生效降级为 pod 内进程重启——IPC 控制方法 + supervisorctl](./0014-catalog-inpod-reload.md) | Accepted（2026-09-20，Issue #174 拍板） |
| 0015 | [RKE2 迁移——paseo 暴露面集群内网化与网关上游矩阵收口](./0015-rke2-internal-exposure-and-upstream.md) | Accepted（2026-09-26，Issue #193 两轮评审定稿；取代 0012、部分取代 0004 http 矩阵）；决策 4 被 0028 取代 |
| 0016 | [部署治理边界重构——静态面纳入 infra-gitops（Flux），动态面留控制面](./0016-static-plane-into-gitops.md) | Accepted（2026-09-26，Issue #198 对齐；修订 infra-gitops#6/#7 登记的飞地边界，无 ADR 级取代；执行时点 = RKE2 迁移验收后；决策 5 的 worker 镜像映射内化由 [#206](https://github.com/lorelum/agent-platform/issues/206) 落实，操作见[运维手册](../acceptance/ops-runbook.md#worker-镜像映射初始化升级与回退206)） |
| 0017 | [退役自动 idle 回收](./0017-retire-automatic-idle.md) | Accepted |
| 0018 | [退役 CP 会话治理与独立 worker wake](./0018-retire-cp-sessions.md) | Accepted（2026-10-04，#208/#223）；部分取代 0001/0002/0005/0006，会话职责退出、IPC v2与迁移10；无人值守执行职责被 0020 部分取代 |
| 0019 | [网关管理写采用 persist-first 确认](./0019-gateway-persist-first.md) | Accepted（2026-10-04，#224 关联 #213，产品 B 获批） |
| 0020 | [Pi 临时执行——信任边界、执行授权生命周期与运行/收集/交付分阶段](./0020-pi-ephemeral-execution.md) | Proposed（2026-10-08，#234；验证门槛未过） |
| 0021 | [网关三协议分组与执行授权校验](./0021-gateway-protocol-groups-execution-auth.md) | Proposed（2026-10-08，#234；部分取代 0003/0010/0011，保留 0019） |
| 0022 | [llm-gateway 按协议服务，不适配 agent](./0022-client-neutral-gateway.md) | Accepted（2026-10-13，#264；部分取代 0003/0021） |

| 0023 | [常驻 Codex 只经 Paseo 交互，catalog 失败保留 Pod](./0023-paseo-resident-catalog.md) | Proposed（2026-10-15，#275；产品边界已授权，本地镜像验证通过，集群 live 待验）；共享重启激活路径被 0030 部分取代 |

| 0024 | [按运行形态编排，按 agent 隔离原生知识](./0024-agent-module-boundaries.md) | Accepted（2026-10-15，#276；实施与验收见 #279、#280）；公共常驻资产归属及本轮迁移限制被 0029 部分取代，目录映射及迁移范围被 0033 部分取代，原生依赖边界保留 |

| 0025 | [常驻数据、镜像资产与容器可写层的责任边界](./0025-resident-data-and-assets.md) | Accepted（2026-10-16，#277）；OMP 原生登录数据库的普通卷限制被 0031 部分取代 |
| 0026 | [Paseo 稳定身份以专属 Secret 持久化](./0026-paseo-identity-secret.md) | Accepted（2026-10-16，#285；现网迁移待验） |
| 0027 | [运行中容器的 IPC 连接登记归 reconciler 持锁收敛](./0027-running-channel-registration.md) | Accepted（2026-10-16，Issue #289 对齐；实现随 #289 PR 合入） |
| 0028 | [网关集群内 HTTP 上游开放 Service DNS、ClusterIP 与 80/3000](./0028-cluster-http-upstreams.md) | Accepted（2026-10-18，Issue #300 请求方确认；取代 ADR 0015 决策 4） |
| 0029 | [单容器多 agent 常驻环境与独立资产交付](./0029-multi-agent-resident-environment.md) | Accepted（2026-10-21，#302）；部分取代 0024，沿用 0025/0026；§6 激活路径被 0030、首轮仅 Codex 范围被 0031、§7 skills 快照与同名冲突边界被 0032 部分取代；§6 职责及目录归属被 0033 部分取代 |
| 0030 | [Codex catalog 采用定向目录刷新与原生 reload](./0030-targeted-codex-catalog-reload.md) | Accepted（2026-10-23，#322）；部分取代 0023/0029 的激活边界 |
| 0031 | [OMP 原生双 YAML 采用 Secret-backed 模板与实例快照](./0031-omp-native-config-snapshots.md) | Accepted（2026-10-24，#321 已确认设计）；部分取代 0025/0029，沿用 0030 定向 reload；模板/快照服务及组合职责归属被 0033 部分取代，快照和安全语义保留 |

| 0032 | [Skills 显式注入与持久化](./0032-skills-explicit-injection.md) | Accepted（2026-10-29，#330/#334）；部分取代 0029 §7，实现待验收；决策 1 的模块职责被 0033 部分取代，覆盖/清理及未知恢复语义保留 |
| 0033 | [四领域、装配所有权与薄控制面协调](./0033-domain-ownership-and-controlplane.md) | Accepted（2026-10-31，#340 维护者授权）；部分取代 0024/0029/0031/0032 的职责和目录条款；当前 PAT 凭据方案被 0034 部分取代，领域所有权保留 |
| 0034 | [CP 原生 GitHub CLI 网页授权替代手工 PAT](./0034-github-cli-browser-authorization.md) | Accepted（2026-10-31，#343 已定方案）；部分取代 0033 的 PAT 凭据/轮换表述，最终布局与真实授权待验收 |

## 关联

- 设计真源：飞书 AP-xx 系列（调研层决策，ADR 是其仓库内固化）
- 对齐流程：触及契约面/部署形态的决策先 issue 对齐（见 AGENTS.md / project-conventions）
