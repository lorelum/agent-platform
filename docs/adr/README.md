# Architecture Decision Records (ADR)

ADR 记录当前架构、必要理由与安全/恢复边界；与实现同步修正，不保存日期或修订流水账。仍影响升级或恢复的退役决策可简短保留并标明 `Retired`。运维步骤归 `docs/operations/`。

## 约定

- 现有主题就地修正，重复内容合并；保留仍有意义的编号和引用，不为同一主题新增记录。引入新的独立信任边界、运行拓扑或核心能力域时新建独立 ADR，不继续堆入总纲 ADR。
- 精简只去除日期、修订流水账、失效内容和重复说明；保留问题背景、关键约束、可行选项、取舍理由、已接受风险及适用边界。
- 职责表、当前方案摘要或源码链接不能代替“为什么这样选”；重新评估条件应指出哪些实际需求或事实变化会使选择不再成立。
- 状态表示设计批准身份，不等于部署或现场验收；具体技术细节以所链接的契约、源码和部署真源为准。
- 文档随实现正常 PR review；密钥值不进入文档。

## 索引

| 编号 | 决策 | 状态 |
|---|---|---|
| 0001 | [Go 编排面与 TS 运维执行端](./0001-go-migration.md) | Accepted |
| 0002 | [Central Paseo 与 Worker 运维拓扑](./0002-worker-runtime-appserver-topology.md) | Accepted |
| 0003 | [独立网关、配置快照与 Secret 边界](./0003-llm-gateway-v2.md) | Accepted |
| 0004 | [网关 HTTPS 上游与出向安全](./0004-gateway-https-upstream-egress.md) | Accepted |
| 0005 | [IPC TCP、单活跃连接与健康分层](./0005-ipc-deploy-transport.md) | Accepted |
| 0006 | [常驻生命周期、释放与恢复](./0006-container-lifecycle-state-machine.md) | Accepted |
| 0007 | [Central Paseo 入口、准入与资源生命周期](./0007-worker-exposure-paseo-vhost.md) | Accepted |
| 0008 | [control-plane 单副本常驻部署](./0008-control-plane-residency.md) | Accepted |
| 0010 | [目录引用与协议默认上游分权](./0010-upstream-alias-preset-groups.md) | Accepted |
| 0011 | [预置上游组自助管理与并发边界](./0011-preset-upstream-group-self-service.md) | Accepted |
| 0013 | [purge 真删资源与登记](./0013-purge-delete-container-row.md) | Accepted |
| 0014 | [catalog 应用与资源重建分离](./0014-catalog-inpod-reload.md) | Accepted |
| 0015 | [RKE2 私有暴露面与证书](./0015-rke2-internal-exposure-and-upstream.md) | Accepted |
| 0016 | [静态 GitOps 与动态资源所有权](./0016-static-plane-into-gitops.md) | Accepted |
| 0017 | [手动资源释放与活动判定边界](./0017-retire-automatic-idle.md) | Accepted |
| 0018 | [CP 资源治理、独立唤醒与 AP 自定义 Run](./0018-retire-cp-sessions.md) | Accepted |
| 0019 | [网关管理写采用 persist-first 确认](./0019-gateway-persist-first.md) | Accepted |
| 0020 | [Pi 临时执行的信任、授权与收集边界](./0020-pi-ephemeral-execution.md) | Retired |
| 0021 | [三协议槽与临时执行授权](./0021-gateway-protocol-groups-execution-auth.md) | Accepted |
| 0022 | [llm-gateway 按协议服务，不适配 agent](./0022-client-neutral-gateway.md) | Accepted |
| 0023 | [常驻交互经 Paseo，配置失败保留 Pod](./0023-paseo-resident-catalog.md) | Accepted |
| 0024 | [原生知识与公共编排依赖边界](./0024-agent-module-boundaries.md) | Accepted |
| 0025 | [常驻数据、镜像资产与容器可写层的责任边界](./0025-resident-data-and-assets.md) | Accepted |
| 0026 | [Paseo 稳定身份以专属 Secret 持久化](./0026-paseo-identity-secret.md) | Accepted |
| 0027 | [运行中容器的 IPC 连接登记归 reconciler](./0027-running-channel-registration.md) | Accepted |
| 0028 | [网关集群内 HTTP 上游开放 Service DNS、ClusterIP 与 80/3000](./0028-cluster-http-upstreams.md) | Accepted |
| 0029 | [单容器多 agent 常驻环境与独立资产交付](./0029-multi-agent-resident-environment.md) | Accepted |
| 0030 | [Codex catalog 采用定向目录刷新与原生 reload](./0030-targeted-codex-catalog-reload.md) | Accepted |
| 0031 | [OMP 原生双 YAML 采用 Secret-backed 模板与实例快照](./0031-omp-native-config-snapshots.md) | Accepted |
| 0032 | [Skills 显式注入与持久化](./0032-skills-explicit-injection.md) | Accepted |
| 0033 | [领域边界、装配所有权与薄控制面协调](./0033-domain-ownership-and-controlplane.md) | Accepted |
| 0034 | [平台本地账号、多用户资源归属与实例公共资源库](./0034-local-accounts-and-resource-ownership.md) | Accepted |
| 0035 | [外部连接授权与交付（GitHub OAuth 与 Lark 应用/用户授权）](./0035-external-connections-github-and-lark.md) | Accepted |
| 0036 | [Paseo Central、Worker Bridge mTLS 与工作区/终端边界](./0036-worker-bridge-mtls-and-terminal.md) | Accepted |
| 0037 | [MCP 显式注入与原生 Plugin/Hook 治理](./0037-mcp-and-native-plugin-governance.md) | Accepted |
| 0038 | [临时隔离沙箱域（AP Sandbox）的信任、协议与交付边界](./0038-ephemeral-sandbox-domain.md) | Proposed |
