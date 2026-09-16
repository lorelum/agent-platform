# control-plane 常驻化迁移验收记录

- **Issue**：[#132](https://github.com/lorelum/agent-platform/issues/132)（六条修正 + 三处细化）；**PR**：#133；**ADR**：[0008](../adr/0008-control-plane-residency.md)；发布镜像 `baseline-v2.3`
- **迁移形态**：host 二进制（`:8090` + vhost `节点内网IP:8091`）→ 集群内单副本 Deployment（`agents/control-plane`，replicas=1 + Recreate，ServiceAccount `control-plane`）
- **执行依据**：`deploy/baseline/README.md`「control-plane 常驻化」迁移 runbook（本次迁移实测一次走通）

## 验收结果

| # | 验收项 | 结果 | 证据 |
|---|---|---|---|
| 1 | in-cluster 认证启动 | PASS | 零 K8s 显式 env（无 `CONTROL_PLANE_K8S_*`），经 `KUBERNETES_SERVICE_HOST/PORT` + SA 投影构造 client；`/healthz` `/readyz` ok |
| 2 | stdio 本地开发模式不回归 | PASS | stdio 冒烟：无 K8s env → 本地模式，不做 in-cluster 发现（模式判定规则生效） |
| 3 | SA token 轮换跟随 | PASS（机制） | client 走 `BearerTokenFile`（client-go 构造即读）、RESTLogReader 每请求重读 token 文件；单测覆盖轮换窗口与空 token 拒绝（`TestRESTLogReaderTokenFileRotation` / `TestRESTLogReaderEmptyTokenFileRejected`） |
| 4 | 网关双面可达 | PASS | NetworkPolicy 放行 control-plane Pod → 8080 + 8081；集群内 `/health` ok + models 列表回读。**管理面为首次接通**（host 形态 admin token 从未配置，见发现 1） |
| 5 | worker 供给与 runtime 注册 | PASS | 新建容器 `live-cp-*` running；runtime IPC 4600 注册（logs 端点可读 supervisord 日志） |
| 6 | Pod 重启恢复 | PASS | pod 重建后 DB 装载与容器状态恢复，containers 10 行一致 |
| 7 | 手机端到端通道 | PASS | CF 边缘 → tunnel → `paseo-router`（selector 形态）→ vhost（downward API `$(POD_IP):8091`）→ worker daemon，手机实连对话成功 |
| 8 | DB PVC 迁移一致性 | PASS | host DB `wal_checkpoint(TRUNCATE)` 干净检查点后灌入 PV；容器表 10 行无损（`grep -oE '"name"' \| wc -l` = 10） |
| 9 | 回滚路径留档 | PASS | 回滚包 = host 二进制 `/tmp/control-plane-130` + `~/cp-env.sh`（env 源）+ `~/cp-migration-backup.db`；README 回滚四步可用 |
| 10 | host 形态退场 + 反向验收 | PASS | host `:8091` 已无监听；集群内 ClusterIP `agents/control-plane:8090`（→ 8080）可达 |

## 迁移有效性（runbook 实测）

- **DB/WAL 迁移**：停 host CP → 确认进程退出 → `PRAGMA wal_checkpoint(TRUNCATE)`（返回 `0|0|0`，干净检查点）→ 备份 → manifest apply（空库起）→ scale 0 → 灌 PV（local-path 目录 `chown 1000:1000`）→ scale 1。`fsGroup=1000` + `runAsUser/Group 1000` 下 SQLite 直接读写 PV 无权限问题。
- **paseo-router selector 切换**：核对 Pod 标签（`app.kubernetes.io/name: control-plane`）→ Service 切 selector → 显式删除旧 manual Endpoints（kubectl apply 不删存量对象）→ endpoints 指向 Pod `10.42.0.33:8091` → 外部探针 200。
- **vhost 探针**：readinessProbe `/readyz` + livenessProbe `/healthz`；vhost listener 先于 API listener 绑定，单 readiness 覆盖双面。

## 迁移过程发现

1. **网关管理 token 历史缺失（host 形态遗留）**：`CONTROL_PLANE_GATEWAY_ADMIN_TOKEN` 在 host 形态从未配置——控制面的网关管理代理恒 503。迁移时从 `llm-gateway-secrets`（`admin-token` 键）补灌 `control-plane-secrets`，集群内管理面首次接通。host 形态"能跑"掩盖了管理面断链；`deploy/platform/control-plane-secrets.yaml.example` 现已含该键占位。
2. **墓碑配额 bug（[#134](https://github.com/lorelum/agent-platform/issues/134)，已修复入库）**：迁移后新建容器 409 container limit reached——`MaxContainers` 计数把 deleting 墓碑计入，历史 purge 永久侵蚀配额。live 应急 = `kubectl set env` 提至 20（manifest 已同步同值）。修复 = 计数排除 `released`/`deleting`（PR #135；failed 仍计数——持有集群对象），随下次 CP 发布节点生效后 live 复验。
3. **manifest 是 env 唯一真源**：live `kubectl set env` 应急产生的漂移必须回写 manifest，否则下次 apply 静默回滚漂移。

## 集群终态

- `agents/control-plane`：Deployment（`baseline-v2.3`，replicas=1 + Recreate，SA `control-plane`，探针 /readyz /healthz）+ Service（ClusterIP 8090→8080）+ PVC `control-plane-data`（5Gi）
- env 布局：`POD_IP`（downward，先声明）+ `TRANSPORT=tcp` + 双 `secretKeyRef`（`control-plane-secrets`: api-token / gateway-admin-token）+ `WORKER_IMAGE_DIGEST`（不可变引用）+ `WORKER_SECRET_NAME` + `MAX_CONTAINERS=20` + PASEO 三项（vhost `$(POD_IP):8091`）
- K8s 认证零 Secret、零 env：SA 投影（token 自动轮换）+ runtime 默认 worker Service FQDN（零 dial 配置）
- `paseo-router`：selector 形态（→ control-plane Pod 8091）；host 形态 manual Endpoints 已删
- worker 供给面不变：digest 直引 + `happy-secrets`
- host 侧：无监听进程；回滚包留档（观察期后处置）
