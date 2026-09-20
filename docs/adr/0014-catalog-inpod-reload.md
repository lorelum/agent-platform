# ADR 0014: catalog 激活生效降级为 pod 内进程重启——IPC 控制方法 + supervisorctl

- **状态**：Accepted（Issue #174 维护者拍板方案 B；paseo 同批重启拍板见 #174 评论）
- **日期**：2026-09-20
- **决策者**：维护者（Issue #174）
- **关联**：Issue #111（激活链与 startup-only 口径源头）、Issue #174（本决策对齐与验收）、Issue #92（一次重建窗口口径）、`ipc/ipc.schema.json`、`internal/lifecycle/lifecycle.go`、`agent-runtime/src/handlers/reload-catalog.ts`、`deploy/baseline/supervisord.conf`
- **取代**：无——不 supersede 任何 ADR（0006 状态机无状态迁移变化、0002 worker 拓扑不变、0005 IPC 传输不变）；修订的是 #111 的实现级口径（issue 级决策，非 ADR）

## 背景

### 问题

#111 口径下 catalog 激活的生效机制是「patch per-worker ConfigMap → 一次全量 pod 重建（Deployment Recreate）」。live 使用暴露的代价：

1. **容器可写层丢失**：手工安装的 CLI/工具/非 PVC 路径配置随每次激活消失（3 块 PVC 与集群对象保留，丢的是容器层）；
2. **重建窗口过宽**：4500/6767/4600 三端口全断一次、在途 turn 中断、30s+ 窗口 + IPC 注销/重注册一轮。

根因只是 codex 的 `model_catalog_json` 为 **startup-only**——进程只在启动时读模型目录，之后文件更新不重读。生效需要的实质是「codex 进程重启一次」，pod 重建把会话面之外的代价全部牵连进来。

### 约束与决策驱动

- codex 上游无 catalog 热重载机制（无 SIGHUP/协议方法），纯热载不可行；
- worker 单副本 + 3 RWO PVC：Deployment 只能 Recreate，滚动并存不可行（双 codex 写同一 PVC 是 0002 的状态分裂风险）；
- pod 内重启 app-server 的全部恢复机制已 live 验证（M2 验收三 kill 注入之一即杀 app-server：agent-runtime ws 断线退避重连 + 重连后 turn 对账收敛 #126/#129 全 PASS）；
- supervisord 控制通道现成（unix socket + supervisorctl，B1 拓扑验证与 verify.sh 运维同源）；
- IPC 契约方法只增不删（ipc.schema.json 纪律）：旧 worker 对新方法回 -32601，天然可探测；
- paseo daemon 自 spawn 的 codex stdio 实例也在其启动时读 catalog——只重启 app-server 会留下手机侧模型表 stale 的暗礁。

## 考虑的选项

### 选项 A：维持 pod 重建（现状）

- 方案：激活链 CM patch 后显式 `operator.Restart`（pod template annotation → Recreate 重建）。
- 优点：无需任何新机制；生效判据（pod Ready + IPC 重注册）已验证。
- 缺点 / 风险：可写层持续丢失（不可随时间自愈）；三端口断、在途 turn 中断、30s+ 窗口原样存在。
- 迁移与回退：无。

### 选项 B：IPC 控制方法 + pod 内进程重启（选定）

- 方案：新增 IPC `agent/reload-catalog`（params 携带期望 catalog 的 sha256）→ agent-runtime 等文件 hash 匹配后 `supervisorctl restart codex-app-server paseo-daemon` → 等 app-server ws 重连 → 应答。pod 与可写层不动。
- 优点：可写层保留；影响面从三端口缩到单进程（IPC 通道全程不断）；生效判据更强（hash 闭环 + 新进程活体证明）；断链自愈。
- 缺点 / 风险：IPC 契约扩展；CP/worker 双镜像须同批升级（未升级窗口走兜底，体验回退到选项 A）；在途 turn 仍中断一次（对账收敛，与 A 相同）。
- 迁移与回退：方法只增不删，旧 worker 自动落兜底；回退 = revert PR。

### 选项 C：控制面 k8s exec supervisorctl

- 方案：CP 直接 exec 进 pod 执行 supervisorctl，不改 IPC 契约。
- 优点：无需 IPC 方法。
- 缺点 / 风险：需新增 pods/exec RBAC；与 IPC 形成两套并行的 pod 内控制通道，违背「agent-runtime 是 pod 内会话面管理者」（0002 边界的引申）——控制面越过节点点直插容器内进程管理。
- 迁移与回退：不采纳。

## 决策

1. **激活生效 = pod 内进程重启**：CM patch 后 CP 经 IPC `agent/reload-catalog` 指示 agent-runtime：等 `/etc/codex-config/model-catalog.json` 内容 hash 与期望一致（kubelet 刷新窗口，上限 120s）→ `supervisorctl restart codex-app-server paseo-daemon`（两个 codex 实例一次对齐）→ 等 app-server ws 重连成功（supervisorctl 返回 ≠ 4500 就绪）→ 应答 `{restarted}`。CP 侧预算 210s，链体在后台 goroutine（202 异步语义不变）。
2. **hash 闭环为生效前置**：CM data 值与 pod 内文件字节一致（renderConfigMap 四键原样透传 + ConfigMap 卷挂载 verbatim 写入），CP 以渲染串 sha256 下发、TS 以文件 sha256 比对——kubelet 刷新窗口内不得重读旧 catalog；判据强于旧口径的「pod Ready」（不证明 catalog 被读过）。
3. **幂等在 TS 侧 `lastApplied` hash**：同 hash 重入 → `restarted=false` 零重启；无论 CM 是否变化 CP 都调用——顺带收敛「上次链断在 CM patch 后、生效前」的旧边界（#111 的人工 restart 收敛口径在本链上作废）。agent-runtime 自身重启丢 lastApplied，首次多一次重启（无害收敛）。
4. **三类失败统一兜底全量重建**：-32601（worker 未升级）/ IPC 通道断与超时 / supervisorctl 失败 → 审计 `container.catalog.reload_fallback` → 原 #111 重建链（annotation Restart → WaitReady → IPC 重注册）。保底语义与 A 等价，不静默半完成。
5. **IPC 控制面边界**：agent-runtime 经 IPC 获得的进程控制仅限 supervisord 托管程序的白名单 restart（`codex-app-server` / `paseo-daemon`）；不 spawn、不 stop、不触 0002 的「不自 spawn 第二实例」边界（拓扑不变，进程管理仍归 supervisord）。
6. **`ReconcileResult` 细分**：新增 `ConfigMapChanged` 按对象布尔，供未装配 reloader 的兜底路径判定「catalog 内容是否变化」——Deployment/Service 的 drift 修复不再误触发生效语义。
7. **不做的**：released→wake、镜像 digest 升级 rollout 仍全量重建（期望态语义）；不追求 codex 上游真热载；`PUT /v1/catalog/profiles/{id}` 只 patch CM 不生效的静默半完成口径维持（激活链才是 sanctioned 生效路径）；restart 端点（#169）仍为 deployment 滚动重建口径。

## 理由

需求的实质是「codex 进程重启一次」。选项 B 的全部恢复机制（ws 重连 + turn 对账）已被 M2 故障注入直接验证过、supervisord 控制通道是现成基建——新增的只是一条 IPC 方法与一段编排。选项 A 的可写层丢失不可自愈且是 live 使用的主要痛点；选项 C 的 exec 通道以 RBAC 扩张和双控制通道为代价换取零契约变更，方向与「会话面自治于 pod 内」的架构走势相反。B 的升级顺序风险（CP 先于 worker）由 retag job 单 tag stamp 三镜像的既有 SOP 天然消解。

## 代价 / 风险

### 正向影响

- 激活不再丢容器可写层（手装 CLI/配置存活）；pod 名与 IPC 通道跨激活稳定；
- 影响面从三端口全断缩到单进程重启；生效判据从「pod Ready」升级为「新 catalog 确定被读到 + 新进程活体」；
- 激活链断在生效前的窗口可被重复激活自愈（不再依赖人工 restart）。

### 负向影响与接受的风险

- 在途 turn 仍中断一次（接受：与旧口径相同，#126/#129 对账收敛已 live 验证）；
- CP 先升级而 worker 未升级的窗口内，激活一律走兜底全量重建（接受：行为正确、体验临时回退；同 tag 部署使窗口趋零）；
- paseo 手机通道在生效瞬间瞬断一次（接受：与旧 pod 重建行为等价，daemon 密钥/配对在 PVC 不丢）。

### 迁移 / 运营影响

- 部署：CP manifest tag bump `baseline-v2.11`（retag job 同 tag stamp 三镜像，worker 侧 agent-runtime 改动同批生效）；升级 SOP 不变；
- 审计：新增 `container.catalog.reload_fallback`；`container.catalog.activated` 增加 `mode` 字段（in-pod / full-rebuild / none）；
- 契约：IPC 方法枚举只增；openapi catalog-profile 端点描述同步（响应结构不变）。

## 何时重新评估

- codex 上游提供 catalog/config 热重载接口（SIGHUP 或协议方法）→ pod 内重启可进一步降为零重启，本决策的 hash 轮询段可退役；
- 出现更多 pod 内进程控制需求（单程序重启、状态查询泛化等）→ 评估把 supervisorctl 通道泛化为受控的进程管理方法族（届时 IPC 契约再对齐，白名单边界仍适用）；
- `container.catalog.reload_fallback` 审计在 live 持续高位（IPC 控制通道反复失败）→ 重估选项 B 与 C 的取舍。

## 证据与关联

- Issue #111（激活链与 startup-only 口径）、#174（方案对比、拍板与验收清单）、#92（一次重建窗口口径）、#126 / #129（断连 turn 对账）
- `docs/acceptance/m2.md`（三 kill 故障注入 live 验证：杀 app-server → ws 重连 + 对账全 PASS）
- `ipc/ipc.schema.json`（agent/reload-catalog + catalogSHA256）、`internal/lifecycle/lifecycle.go`（激活链）、`agent-runtime/src/handlers/reload-catalog.ts`、`deploy/baseline/supervisord.conf:18-28`（supervisorctl 控制通道）
