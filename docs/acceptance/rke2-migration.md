# k3s → RKE2（core-01）历史迁移记录（#193 / ADR 0015）

> 本文保留当时的迁移过程；当前部署与凭据配置以[部署说明](../../deploy/baseline/README.md#部署rke2-core-01)为准。
> 数据迁移 = **方案 B**：只迁 control-plane SQLite，worker 全部重新供给（PVC 不迁）、
> hostnames 自动按新形态（`ctr-<hex12>.agent.internal.lorelum.com`）派生、手机逐台重配对。
> 全程单写者纪律：**任何时刻只允许一个 control-plane 写同一 SQLite**。
> 命令中 `<老KUBECONFIG>` / `<新KUBECONFIG>` 为两集群 kubeconfig 路径（新集群 =
> `/etc/rancher/rke2/rke2.yaml`，需 root；`kubectl` 在 `/var/lib/rancher/rke2/bin`）。

## 阶段 0：前置检查（迁移日前完成，三项独立并行）

### 0.1 节点镜像凭据（infra-clusters#1）

```bash
# core-01：值取自老 VPS /etc/rancher/k3s/registries.yaml（凭据不进任何 Git 产物）
sudo systemctl restart rke2-server   # 单节点控制面 1-2 分钟不可用，挑 CI 空闲时段
# CP 必须 ≥ baseline-v2.18：#193 的 ctr- 前缀是编译期常量（无 env 通路），
# v2.16/v2.17 二进制仍派生 worker- 前缀（#194 改码未 bump CP 镜像，迁移窗口
# 实测发现，release #199 补切）
sudo crictl pull ghcr.io/lorelum/agent-platform/control-plane:baseline-v2.18   # 验证
```

### 0.2 集群侧前置（infra-gitops#6）

newapi Service 加 3000 端口 + `*.agent.internal.lorelum.com` 通配 Certificate 落 agents ns。
合入 PR 前确认 agents ns 已建（阶段 1.1）——ns 未建时 Flux 持续报
`namespaces "agents" not found`，且**同 root 普通资源整批 dry-run 失败，其他服务
的待发布变更一并 withheld**（迁移窗口实测：PR #7 已合入的 newapi `:3000` 端口
在 ns 建立前始终未被应用，ns 建好 + `flux reconcile` 后 10 秒收敛落位——不是
"自愈型失败，无数据风险"的轻量故障，是 apps root 级发布停摆）。ADR 0016 起 ns
随静态面入 Git（cluster-definition staged apply 先行批），此失败模式被结构性消除。

```bash
kubectl --kubeconfig <新KUBECONFIG> -n agents get certificate agents-agent-internal-tls -w
# 等 READY=True（cert-manager LE DNS-01，约 1-2 分钟）
```

### 0.3 REALITY 链路预检（手机链路唯一无法从 Git 证明的假设）

从任一已登记内网设备（手机/桌面浏览器经既有内网代理）访问一个**从未使用过的随机域**：

```text
https://precheck-<随机6位>.agent.internal.lorelum.com
```

- 预期：**Traefik 404**（证明设备侧 `internal.lorelum.com` 后缀分流 + 远端解析 + 多标签
  域名命中 CoreDNS rewrite，一次到位）
- 解析失败 / 超时 = 假设不成立，**停止迁移**先解决设备侧路由（既有内网服务均为静态
  单标签域，动态多标签只有此预检能实证）

## 阶段 1：新集群基础设施（无停机，可白天执行）

### 1.1 namespace 与密钥

```bash
cd deploy/baseline
kubectl --kubeconfig <新KUBECONFIG> apply -f manifests/namespace.yaml

# 三 Secret 集群间管道（含 llm-gateway-secrets 的全部上游预置组键）：
# 值不落盘；jq 清洗跨集群元数据（uid/resourceVersion/managedFields 等会被
# apiserver 拒绝或留下脏 last-applied 状态）
for s in happy-secrets llm-gateway-secrets control-plane-secrets; do
  kubectl -n agents --kubeconfig <老KUBECONFIG> get secret "$s" -o json \
    | jq 'del(.metadata.uid,.metadata.resourceVersion,.metadata.creationTimestamp,.metadata.annotations,.metadata.managedFields)' \
    | kubectl -n agents --kubeconfig <新KUBECONFIG> apply -f -
done
./scripts/bootstrap-secrets.sh   # 复核逐对象逐键就绪（NS/KUBECTL 按 env 覆盖）
```

### 1.2 网关（apply.sh 首跑拆步之一）

```bash
./scripts/apply.sh infra   # ns → secrets 校验 → 网关 → paseo ingress 步
```

- **网关步前置（live 修正，#193 迁移窗口实测）**：阶段 1.1 Secret 管道完成后**立即把
  `upstream-base-url` patch 为域名形态**（`http://newapi.infra-prod.svc.cluster.local:3000`，
  `upstream-api-key` 暂留老值）——迁移过来的老值是 IP literal，而注入机制已随 #193 退役，
  v2.15 二进制对未注入的 http literal 一律 fail-closed：不 patch 则网关进程起不来
  （崩溃循环），apply.sh 网关步的 rollout 就绪门禁必卡 300s 超时
- **预置组 base-url 的 literal 老值不阻塞启动**（启动只校验生效槽三项：`StartStore`
  →`buildSnapshot`；预置组仅在管理面写/激活时矩阵校验，v2.15 源码实证）——但激活或改组
  时会矩阵 400（latent 陷阱）：建议同窗口把 `upstream-<alias>-base-url` 的 literal 老值
  一并 patch 为域名形态（api-key 留老值，激活前经 newapi 重发令牌再补）；组语义 =
  同实例多账号（老集群同源同端口不同令牌），重指新源即保真
- 网关步成功即止：**paseo ingress 步在证书 READY 前必然 fail-closed（设计使然，非故障）**——顺序为 ns → bootstrap 密钥 → 网关，证书 READY（阶段 0.2）后再补 ingress 步
- NP 的 `__NODE_IP__` 由 apply.sh 自动渲染为节点 IPv4 InternalIP（单节点 = 公网 IP；
  manifest 零明文 IP——**ADR 0016 PR2 后此句过期：改为节点 IP 字面值入 Git**）。
  **双栈节点**（core-01 实测）jsonpath 会空格连接返回 v4+v6 两个
  InternalIP——apply.sh 过滤取 IPv4（矩阵 IPv4-only，ADR 0004），整体 sed 会渲染非法 CIDR
- **网关上游死窗（预期，勿误判）**：本步起至阶段 3.2 上游切换之间有两种设计内形态——
  ① base-url 未 patch（或 patch 前）：网关 fail-closed **起不来**；② patch 后：网关运行
  但 api-key 为老值，上游 401 **不通**。切换前一切上游报错先对照此说明

### 1.3 paseo 入口（证书 READY 后）

```bash
kubectl --kubeconfig <新KUBECONFIG> -n agents apply -f manifests/worker-router.yaml
kubectl --kubeconfig <新KUBECONFIG> -n agents apply -f manifests/paseo-ingress.yaml
# worker-router Service（selector → CP pod:8091 vhost）先于 IngressRoute：
# 后端 Service 缺失 = Traefik 无 endpoint、手机 ws 直接 1006（窗口实测缺口；
# apply.sh 的 paseo ingress 步已同步补 apply）
```

## 阶段 2：数据迁移（维护窗口，单写者纪律）

### 2.1 停老写者

```bash
kubectl -n agents --kubeconfig <老KUBECONFIG> scale deploy control-plane --replicas=0
kubectl -n agents --kubeconfig <老KUBECONFIG> get pods -l app.kubernetes.io/name=control-plane -w
# 确认 Pod 退出（Terminating 消失）后才进入下一步
# 老集群 worker 保持运行不受影响（独立进程；模型流量走老网关）
```

### 2.2 WAL 收口与导出（live 实测 WAL 曾为主文件 15 倍——裸拷必丢数据）

```bash
# 老 PVC 上 checkpoint（CP 已停——用临时 pod 挂 PVC 执行，镜像含 sqlite3）：
kubectl -n agents --kubeconfig <老KUBECONFIG> run wal-checkpoint --rm -it \
  --image=keinos/sqlite3 --restart=Never \
  --overrides='{"spec":{"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"control-plane-data"}}],"containers":[{"name":"c","image":"keinos/sqlite3","command":["sqlite3","/data/control-plane.db","PRAGMA wal_checkpoint(TRUNCATE);"],"volumeMounts":[{"name":"data","mountPath":"/data"}]}]}}'
# .db-wal/.db-shm 应清零/消失；随后导出单文件（kubectl cp）+ md5 留档
```

- 临时 pod 必须 `securityContext: runAsUser/runAsGroup/fsGroup 1000`（CP 镜像
  USER node=1000；默认 uid 错位 → SQLite 退只读打开 → checkpoint 报 readonly，
  窗口实测）
- **checkpoint 输出未核验（busy=0）且 `-wal` 清零确认前，禁止 `kubectl cp`**：
  窗口实测曾在 checkpoint 报错后继续导出，拿到缺 WAL 的旧快照——`integrity_check`
  对旧快照同样返回 ok，只有源头核验能兜住。`0|N|N` 与 `0|0|0` 均为成功形态
  （后者 = WAL 已在连接打开时自动恢复进主库：主库 mtime 前跳 + `-wal`/`-shm`
  消失即证据）

### 2.3 新集群灌库

```bash
kubectl --kubeconfig <新KUBECONFIG> -n agents apply -f ../../platform/control-plane-rbac.yaml
# ^ SA/Role/RoleBinding——漏 apply 则 Pod 因 SA 不存在卡创建（窗口实测缺口；
#   老集群为历史存量，runbook 初版漏引）
kubectl --kubeconfig <新KUBECONFIG> -n agents apply -f ../../platform/control-plane.yaml
kubectl --kubeconfig <新KUBECONFIG> -n agents scale deploy control-plane --replicas=0
# 临时 pod 挂 control-plane-data，kubectl cp 灌入覆盖空库，并删除空库残留的 -wal/-shm
kubectl --kubeconfig <新KUBECONFIG> -n agents scale deploy control-plane --replicas=1
kubectl --kubeconfig <新KUBECONFIG> -n agents rollout status deploy/control-plane --timeout=300s
```

### ⚠️ 回滚 checkpoint（终审修正，执行人必读）

**DB 级干净回滚窗口截止于此步 scale 1 之前**（灌库完成、未起写）。CP 起写后
reconcile 会立刻把 DB 内 worker 行改写为 ctr- 域形态并触发重建——此后 DB 反灌
老集群无法被老暴露线（`worker-*.lorelum.com` + 旧 vhost 白名单）服务，回滚语义
变为 **fix-forward 或接受割接后写入丢失**。本 runbook 任何阶段都不得按
"分钟级可退"执行——起写前想清楚。

## 阶段 3：接线与验证

### 3.1 worker 重建——release → session start 接力（reconcile 是 repair-only）

初版此处写"reconcile 自动重建"，窗口实测证伪：reconcile 对 NotFound 只报错不
创建（`internal/k8s/reconcile.go`），迁移过来的 running 行 + 对象缺失会被打
`failed/object_missing`（不在重试白名单）。真实路径（窗口实测走通，纯 API、
CP 保持运行）：

```bash
# ① 逐台 release——Release 接受 running/failed（storage CAS 顺带清
#    failure_reason），Scale 对 missing object 显式容忍
curl -sS -X POST -H "Authorization: Bearer <api-token>" \
  http://control-plane.agents.svc.cluster.local:8090/v1/containers/<ctr-id>/release
# ② 逐台 session start（body {}）——唤醒钩子同步重供给：同 ID 全新对象
#    （Deployment/Service/PVC×3/ConfigMap/IPC Secret）、空 PVC、hostname 自动
#    派生 ctr-<hex12>.agent.internal.lorelum.com；session 调用本身可能因
#    runtime 未就绪报错——无妨，唤醒副作用已完成
curl -sS -X POST -H "Authorization: Bearer <api-token>" -d '{}' \
  http://control-plane.agents.svc.cluster.local:8090/v1/containers/<ctr-id>/session
# ③ watch 等 3 个 ctr-* Ready
kubectl --kubeconfig <新KUBECONFIG> -n agents get pods -w
```

CP API Service 端口 = **8090**（targetPort 8080）——直打 ClusterIP:8080 不通
（窗口实测踩坑）。

### 3.2 网关上游切换三动作（Secret watch 热载零重启）

```bash
# ① newapi 侧为网关签发专用 token（newapi 管理界面，token 值不进任何记录）
# ② patch Secret（域名形态 + :3000——IP literal 会被配置面矩阵拒绝）：
kubectl --kubeconfig <新KUBECONFIG> -n agents patch secret llm-gateway-secrets \
  -p '{"stringData":{"upstream-base-url":"http://newapi.infra-prod.svc.cluster.local:3000","upstream-api-key":"<token>"}}'
# ③ 经网关数据面 E2E 实测（死窗至此关闭）。
# 探针必须带 app=codex-worker label：网关 ingress NP 对数据面 :8080 仅放行
# worker 与 control-plane 来源，无标签 pod 会被 NP 拒（超时——极易误报成
# "切换失败"）。无需 Authorization 头：数据面丢弃入站凭据，上游 Bearer 由
# 网关注入
kubectl --kubeconfig <新KUBECONFIG> -n agents run gw-e2e --rm -it \
  --labels="app=codex-worker" --image=curlimages/curl --restart=Never -- \
  curl -s http://gateway:8080/v1/models
```

### 3.3 冒烟与手机重配对

```bash
./scripts/verify.sh
# CP API 冒烟（ops-runbook 命令）：healthz / 容器列表
```

手机逐台重新配对：`ctr-<hex12>.agent.internal.lorelum.com`（hex12 = 容器 ID 去
`ctr-` 前缀 = kubectl 里看到的对象名）+ PASEO_PASSWORD（`happy-secrets` 的
`paseo-password`，随阶段 1.1 管道已同值迁移）。每台发一条消息确认全链（私有
Traefik → vhost → paseo daemon → worker → 网关 → newapi → 模型）。

## 阶段 4：观察期与老集群退役（验收后另议，此处仅登记）

- 老集群 worker scale 0 / 留档；观察期后销毁
- **CF `*` 通配 A 记录与 `tls-lorelum-com` 为 notify 等既有服务共用设施——不随迁移
  删除**；退役清单单独评审时一并复核观察项：public DNS 上存在若干
  `*.internal.lorelum.com` 的 CF 代理记录（非 REALITY 客户端辅助线，CoreDNS 路径
  独立故不影响本迁移）与 infra-clusters 文档不变量的边界
- 老集群 1Panel 证书续期流程退出平台依赖面（新线证书全自动续期）

## 回滚路径汇总

| 阶段 | 回滚 | 语义 |
|---|---|---|
| 阶段 1（未灌库） | 直接中止，新集群对象可留可删 | 老集群未动，零成本 |
| 阶段 2.3 scale 1 之前 | 删新库重灌，或整体中止 | DB 级干净回滚（唯一窗口） |
| 阶段 2.3 scale 1 之后 | **fix-forward**（老线无法服务 ctr- 域 worker 行） | 接受割接后写入丢失 |
| 网关上游 | patch 回老值（热载秒级） | 独立于 DB 回滚 |
| 手机 | 配回老地址（老集群未销毁期间） | 逐台操作 |

## 验收记录（2026-09-26，live）

**结论：迁移成功。** 自动化项全绿 + 手机三台实连通过。窗口全程四项障碍全部
fix-forward（均经门禁停下—取证—决策—授权流程处置）：

| # | 障碍 | 处置 |
|---|---|---|
| 1 | apply.sh 双栈节点渲染非法 CIDR；网关对迁移老值（IP literal）fail-closed 起不来 | 热修取 IPv4（#199 回库）；生效槽 + goat/zai 预置组 base-url 提前 patch 域名形态（预置组本不阻塞启动，属激活期 latent 陷阱顺手修） |
| 2 | v2.16/v2.17 CP 镜像均载 worker- 前缀（#194 改码未 bump 镜像；ctr- 是编译期常量，无 env 通路） | 补切 baseline-v2.18（PR #199，发布 SOP 全链演练：预引→merge→tag→retag） |
| 3 | reconcile 是 repair-only：running 行 + 对象缺失 → failed/object_missing（不在重试白名单） | release×3 → session×3 唤醒钩子重供给（3.1 已按实改写） |
| 4 | worker-router Service / control-plane-rbac.yaml 被引用但从未部署（老集群历史存量，apply.sh 与 runbook 双漏） | 窗口内补 apply；本 PR 补录接线与步骤 |

关键证据：证书 LE DNS-01 80 秒签发；DB md5 三方一致（checkpoint 收口后
integrity ok、containers=3、WAL 全量并入）；网关 E2E `/v1/models` 由 401 → 200 +
模型列表（数据面全链闭环：探针→网关→NP→newapi）；3 worker Ready + 9 PVC Bound；
手机 `ctr-<hex12>.agent.internal.lorelum.com`（phone / test-2 / smoke-v210）三台
实连成功。最终镜像形态：CP baseline-v2.18 / 网关 v2.15 / worker v2.17。

遗留（不阻塞验收）：goat/zai 预置组 api-key 待 newapi 侧重发后 patch（激活前
完成即可）；网关 v2.15 二进制（矩阵语义已由 env 退役达成，更严代码随下次 tag
自然带入）；阶段 4 老集群退役（观察期；CF `*` 通配与 `tls-lorelum-com` 为共用
设施不随删）；worker PVC 数据不迁 = 方案 B 既定语义，验收时确认无捞取需求。

## 接管后记（2026-09-26，ADR 0016 PR1 落地）

本 runbook 的执行载体已部分退役：静态面（ns / CP / worker-router / paseo
ingress 的 manifest 与部署）随 infra-gitops PR #9 移库并由 Flux 接管——B 段四项
验收全过（apps Ready / 接管零重启 / scale-0 存活 / env 收敛，managedFields 归
kustomize-controller）。**1.1 / 1.3 / 2.3 的 apply 命令自此为历史记录**，现状
真源 = infra-gitops `apps/prod/agents/`（回滚 = 该仓 git revert）；apply.sh 退为
网关过渡载体 + 密钥校验（已随 PR2 网关移库退役，见后记二）。发布链改双仓 SOP：本仓 tag →
infra-gitops bump PR → Flux rollout。

## 接管后记二（2026-09-26/27，ADR 0016 PR2 落地——网关线，双段接管完结）

网关线（llm-gateway-v2 Deployment / 双 Service / RBAC / 双 NetworkPolicy）随
infra-gitops PR #10 移库并由 Flux SSA 接管，`__NODE_IP__` 运行时渲染随之退役
（两处换节点 IP 字面值 `/32`——决策 3 判定实验定稿，节点更换清单落该仓 agents
README）。接管验收五项全过：apps Ready@3d5ec5b / **网关零重启**（同一只 pod、
RESTARTS 历史计数不增、template revision=1）/ managedFields 归 kustomize-controller
且 kubectl 残留为零 / verify.sh ③ G1 探针全绿（apiserver proxy 路径不变）/
节点 IP 字面值与 live InternalIP 对拍一致；另附 clone 到 main@3d5ec5b 后的只读
`flux diff --path ./apps` 零差异（Git 与 live 完全一致，接管无任何 spec 动作）。
日志实证接管时段零进程扰动（全天 40-60 分钟一次的 watch EOF→重连为 apiserver
轮换常规形态，非报错）。**apply.sh 自此整体退役**（ADR 0016 决策 6/7 完全体；
密钥校验入口 = bootstrap-secrets.sh 直调），本仓 `deploy/` 仅存镜像构建线与密钥
脚本；三线 image tag pin 全在 infra-gitops bump PR。
