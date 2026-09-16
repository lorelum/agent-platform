# ADR 0008: control-plane 常驻化——集群内单副本 Deployment，host 形态退役为回滚包

- **状态**：Accepted
- **日期**：2026-09-16
- **决策者**：jianghan（issue #132 两轮 review 拍板：六条修正 + 三处细化）
- **关联**：Issue #91（集群外桥接）、#109（X509 桥接移除/SA 落地）、#132（本决策实现与验收）、ADR 0001（混合架构）、ADR 0005（IPC 部署传输）、ADR 0007（paseo 暴露面，其"常驻化衔接"动机即本决策）、`deploy/platform/control-plane.yaml`、`deploy/platform/control-plane-rbac.yaml`、`internal/config/config.go`
- **取代**：无（既有 host 形态为过渡态，非既有 ADR 结论）

## 背景

### 问题

control-plane 自 Go 化（ADR 0001）以来以 host 形态运行：VPS 宿主机二进制（`/tmp/control-plane-*`）+ 手工 env（`~/cp-env.sh`）。欠三类债：

1. **运维债**：二进制手动投放、env 手动维护；每次更新重启 = 手机通道断链，触发频率 = 二进制更新频率（ADR 0007 已记录该代价并预告常驻化为收敛手段）。
2. **认证桥接债**：k8s 访问靠显式三 env（API URL + CA + 静态 token），`config.go` 要求三者全有才 `K8sConfigured`；RBAC（`control-plane-rbac.yaml`）虽已备好 SA，但静态 env token 无法跟随 kubelet 投影轮换（Pod 内 token ~1h 刷新），logs reader（`internal/k8s/logs.go`）还持有一份独立静态 token。
3. **dial 桥接债**：runtime 拨号模板默认值即集群内 FQDN（`registrar.go`），host 形态靠 env 覆盖临时桥接（#91）。

### 约束与决策驱动

- 单节点 k3s 基线；SQLite 单写者（WAL）；reconciler 对 worker 期望态单所有权——**任何时刻只允许一个 control-plane 写同一 DB**。
- AP-06：公网入口唯一走 Tunnel；paseo vhost 端口仅集群内可达（禁 `0.0.0.0` 监听的 fail-closed 校验保持）。
- AP-11：业务 Secret（API token / 网关管理 token）值不入仓库，集群 Secret 注入。
- 本地 stdio 冒烟（`go run ./cmd/control-plane`，无任何 K8s env）必须零回归。
- 镜像不可变引用纪律（AGENTS.md）：manifest 禁浮动 tag。

## 考虑的选项

### 选项 A：集群内单副本 Deployment（选定）

- 方案：`deploy/platform/control-plane.yaml`——replicas=1 + Recreate；**不设任何 `CONTROL_PLANE_K8S_*` env**，config 层 in-cluster 自动发现 SA 投影（token 文件轮换，client/RESTLogReader 双路径按文件跟随）；dial 与网关地址走代码默认（默认值即集群内 FQDN）；DB 落 `/data` PVC；vhost 监听 `$(POD_IP):8091`（downward API，满足"具体 IP 字面量"校验零改动）；镜像 `baseline-vX.Y` 不可变 tag（CI release-retag 既有链路）。
- 优点：三类债一次清零；CP 与 worker 同生命周期域；升级收敛为发布节奏；认证自动轮换。
- 缺点 / 风险：迁移需停机窗口（API/路由/vhost 暂不可用，worker 不受影响）；SQLite 仍单点；镜像内容变更需走 tag SOP。
- 迁移与回退：WAL checkpoint runbook + 单写者回滚纪律（见 README「control-plane 常驻化」节）。

### 选项 B：维持 host 形态，仅补 token 轮换

- 方案：host 二进制不动，env 改 `kubectl create token` 长效 token + 定期手工换发。
- 优点：零迁移成本。
- 缺点 / 风险：运维债与 dial 桥接原样保留；token 轮换纯手工；与 RBAC 设计意图（投影轮换）背离。
- 迁移与回退：无迁移；但债不清零。

### 选项 C：双形态并行常态运行

- 方案：host 与集群 CP 长期并存"分工"。
- 优点：无。
- 缺点 / 风险：双写者直碰 SQLite 单写者约束 + reconcile 双所有权冲突——机制性不可行。
- 迁移与回退：排除。

## 决策

**control-plane 正式生产形态 = 集群内单副本 Deployment（选项 A）**，host 形态降级为迁移观察期回滚包（`cp-env.sh` 退出生产路径、观察期后删除）：

1. **拓扑**：replicas=1 + Recreate（禁 RollingUpdate/多副本——单写者 + 单所有权）；SA 挂既有 `control-plane`（RBAC 零变更）。
2. **认证**：统一 `ClientAuth{BearerToken | BearerTokenFile}` 二选一互斥语义（client + RESTLogReader 共用；token 文件每请求/自动重载）；config 模式判定规则：`tcp`+无显式 env→in-cluster（不可用即拒启）；`stdio`+无 env→本地开发；显式 env 部分设置→拒启。显式 env 路径保留（host 回滚包）。
3. **数据**：SQLite on `/data` PVC（5Gi local-path）；迁移按 WAL checkpoint runbook；回滚遵守单写者纪律（scale 0 → 导出 → 确认无并存 → host 启动）。
4. **网络**：API 面 ClusterIP（`control-plane:8090` → targetPort 8080，无公网暴露）；paseo-router 切 selector（ADR 0007 既定衔接，七步 runbook）；网关 NP 放行 CP label 访问 8080/8081。
5. **镜像**：`baseline-vX.Y` 不可变 tag；升级 = merge → main CI 绿 → tag → retag → 改 manifest → apply。
6. **不做**：多副本/HA、外部数据库、自动备份、CP API 公网暴露与前端接入（独立后续）。

## 后果

### 正面

- env 桥接三件（K8s 凭据 / dial 模板 / 网关地址）全部退役，`cp-env.sh` 整体退出生产路径；
- 认证随 kubelet 投影自动轮换，无手工换发；
- CP 重启频率从"二进制更新"收敛为"镜像发布"；运维面（日志/状态）统一进 kubectl。

### 负面与接受的代价

- 镜像内容变更必须走 tag SOP（同 worker/gateway 线，既有纪律）；
- 每次 CP 发布 = 手机通道断几秒（Recreate 单副本，接受——频率已收敛）；
- DB 迁移/回滚需人工 runbook（WAL 语义，操作面变长但一次性）。

## 验证

- 单测：in-cluster 发现与模式判定（config 6 例）、ClientAuth 形态互斥（client/logs）、token 文件轮换跟随（logs reader）；
- live：issue #132 验收标准 10 条（无 K8s env 启动 / stdio 冒烟零回归 / 轮换后操作与 logs / 网关双面 / worker 注册 4600 / 重启恢复 / 手机通道 / PVC 迁移一致 / 回滚单写者 / 反向验收）。
