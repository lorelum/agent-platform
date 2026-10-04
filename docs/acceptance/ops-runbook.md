# 运维手册——容器操作与 paseo 通道日常命令

> 来源：#139 Traefik 切换的 live 实测沉淀，随 #193 RKE2 迁移更新。
> 命令在集群节点执行（RKE2：kubeconfig = `/etc/rancher/rke2/rke2.yaml`，kubectl 在 `/var/lib/rancher/rke2/bin`）；契约真源为 `openapi/openapi.yaml`，本文是运维速查不替代契约。
> 本次切换 live 验收结论：新建零操作接入 / 两 worker 并发 200 / release→502 隔离 /
> purge→404 / 手机实连成功（证据见 issue #139 评论）。

## 访问控制面 API（先拿 TOKEN 与地址）

```bash
TOKEN=$(kubectl -n agents get secret control-plane-secrets -o jsonpath='{.data.api-token}' | base64 -d)
CP=$(kubectl -n agents get svc control-plane -o jsonpath='{.spec.clusterIP}')
BASE="http://${CP}:8090"   # Service 8090 → 容器 8080；单节点宿主可直连 ClusterIP（RKE2 实测）

# 冒烟：
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/healthz"
```

## 容器生命周期（ADR 0006 状态机）

### 创建（202 异步供给）

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"m","framework":"codex"}' "$BASE/v1/containers"
# 可选：catalogProfileId / resources / config（契约 CreateContainerRequest）
# 就绪标志：
kubectl -n agents get pods -l worker=<containerId>
```

### 列表与状态

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers" \
  | python3 -m json.tool | grep -E '"containerId"|"status"'
```

状态语义：`running` / `released`（Scale 0 停算力，对象与 PVC 全保留）/ `deleting`
（purge 执行中/失败残留的瞬态——完成后容器行删除，GET 返回 404，容器名与
幂等键释放；残留行重入 purge 幂等补完清理，ADR 0013）。

### 自动 idle 回收已退役

worker 不再按空闲或旧策略自动释放，停算力需显式 release；released⇒0 漂移修复、现有唤醒、runtime 诊断与 catalog 保留。旧策略 API/UI 与活动计数字段的删除边界见 [ADR 0017](../adr/0017-retire-automatic-idle.md)，控制台升级后刷新，旧脚本按新契约更新。

- **先 CP 后 worker**：停旧 CP 并排除其它旧写者，作 SQLite 一致性备份（SQLite backup 或停写后按 WAL 纪律处理，不能只复制活跃主文件）；先部署无 evaluator 的 CP/控制台并核对迁移，再更新 worker。仅改镜像 tag 不代表存量 pod 已更新；发布仍走 ADR 0016。
- **回退**：迁移 9 已删除策略值，Down 仅恢复全 NULL 列，不能直接用旧镜像配新 schema。停新 CP、恢复对应升级前 DB、核对升级后元数据差异，且在启动旧 CP 前明确禁用旧 idle 配置；否则备份中的旧策略会恢复自动回收。回填列方案须单独验证旧版本兼容性。
- **部署后检查**：running worker 不因旧策略变 released/Scale 0；手动 release/现有唤醒、released 副本收敛、IPC 诊断与 catalog 正常。

### release（停算力；幂等）

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/release"
# 已 released 再调 → 202（幂等，live 实测）；对 deleting 残留行调 → 409（正确拒绝）
```

### 唤醒

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/wake"
# released→creating 202；creating 202/running 200幂等；failed/deleting409；missing404。
# 操作锁忙409 CONFLICT，未提交受理；可读取详情再重试，不制造会话。
```

202后读取容器详情：已有reconciler下一轮（默认60s）核验保留资源、恢复副本、WaitReady和IPC注册，成功进入running；失败查看failureReason。running不证明Paseo/Codex交互健康，另外检查原生通道与agent/status。

`failed/object_missing` 表示保留对象或 PVC 缺失/身份不符，为避免重建空原生数据，不在自动重试白名单。不要反复 wake 或改 refs 猜测恢复：先人工核对 Kubernetes 对象、PVC、DB `k8s_refs_json` 与备份；确认资源确实丢失后，只能显式选择 purge 放弃该 worker，或走专项数据恢复流程。

### purge（真删除，不可逆——连 PVC×3 与容器行）

```bash
# 前置 released；二次确认 confirm=容器ID
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers/<id>/release"
curl -s -X DELETE -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>?confirm=<id>"
# 202 后行即删除：GET → 404，列表不再出现，同名可复用
# deleting 残留行重入幂等（补完清理）；行删除后重调 → 404
# 验证零残留：kubectl -n agents get deploy,svc,pvc | grep <id>
```

### 灾难恢复：DB 丢失后的存量 worker 重新登记（--adopt-worker）

DB PVC 丢失/重建后，存量 worker 的集群对象（Deployment/PVC/Service/IPC Secret）仍在，
但不在新 DB——`RestoreRunning` 只能恢复 DB 已有的行，不会发现集群孤儿。此时用
control-plane 入口二进制的一次性 CLI 重新登记（#91 引入；执行后即退出，
不动集群对象）：

```bash
kubectl -n agents exec deploy/control-plane -- \
  control-plane --adopt-worker <container-id>
# 按现网快照做归属校验 → 读回 owned IPC Secret → DB 落 running + refs(adopted)
```

日常运维不经过该入口（供给与对拍由 API + Reconciler 负责）；它只在
「集群对象在、DB 行没了」的恢复场景使用。

## paseo 手机通道

### 手机配对

地址 `ctr-<hex12>.agent.internal.lorelum.com`（= 容器 ID = kubectl 对象名，三合一零转换；
#193 内网化，经集群内网代理 → CoreDNS rewrite → 私有 Traefik websecureinternal）+
PASEO_PASSWORD（Secret `happy-secrets` 的 `paseo-password`）。**新建容器零操作**
（hostnames 自动派生，kube-dns 实时路由）。

### 通道错误码速查（ADR 0007 决策 6）

| 响应 | 含义 | 处置 |
| --- | --- | --- |
| `unknown paseo host`（404） | 前缀/格式不符（含 `worker-`/`paseo-` 旧前缀），或 Service 已删（purge 后） | 核对 hex12；purge 后属预期 |
| `paseo worker unreachable`（502） | released（endpoints 空）或拨号失败 | wake 或排查 worker pod |
| `Invalid Host header` | daemon 白名单不含该域名 | 存量容器语义，见下 |

### 存量容器接入（hostnames 固化，供给链不回写）

daemon `config.json` 首启固化在 PVC、reconcile 不回写——换域名后的存量容器需手动修补
（迁移方案 B 下全部 worker 重新供给、自动按新形态派生，本节仅保留通用机制）：

```bash
POD=$(kubectl -n agents get pod -l worker=<id> -o jsonpath='{.items[0].metadata.name}')
kubectl -n agents exec $POD -- sed -i 's/<老域名>/<新域名>/' /root/.paseo/config.json
kubectl -n agents delete pod $POD   # 重建重读配置
```

数据语义（live 实测）：`/workspace`、`/root/.codex`（会话）、`/root/.paseo`（配对）
三块 PVC 随容器 ID 走、pod 重建**不丢**；丢的只有容器层（手动 apt 安装、`/root` 散文件）。

## paseo 证书（cert-manager 全自动，无手动续期项）

证书：`*.agent.internal.lorelum.com`（Let's Encrypt DNS-01；cert-manager Certificate
由 infra-gitops 登记落 agents ns，单一源——**签发与续期全自动**，60 天窗口自动轮换，
替代老集群的 1Panel 手动 90 天流程，ADR 0015）。

```bash
# 证书状态巡检（READY 应为 True；Not After 为下次自动续期后到期日）：
kubectl -n agents get certificate agents-agent-internal-tls
kubectl -n agents get secret agents-agent-internal-tls -o jsonpath='{.data.tls\.crt}' \
  | base64 -d | openssl x509 -noout -dates
```

异常处置：Certificate 非 Ready 时按 cert-manager 事件排查（`kubectl -n agents get
events --field-selector reason=cert-manager 的事件名`；DNS-01 依赖 ClusterIssuer
的 CF token，属 infra-gitops 管辖面）。
（历史：`*.lorelum.com`（tls-lorelum-com，1Panel 手动签发）与
`*.worker.lorelum.com` 两条证书线已随 #193 内网化退役，退出续期清单。）

## 上游读取迁移的升级与回退（[#212](https://github.com/lorelum/agent-platform/issues/212)）

- 依 ADR 0016 先发布 tag/CI retag，再在 infra-gitops 分阶段升级 **gateway → CP**。
  升 CP 前检查新管理 GET 的鉴权、脱敏组列表/生效标记、指定 alias 模型查询与错误分类；
  升 CP 后检查两条 CP 读取接口，确认查询其它 alias 不切换数据面上游。
- 新 CP 配旧 gateway 明确返回 `GATEWAY_CAPABILITY_UNSUPPORTED`，不直读 Secret 或直连 fallback。
  回退优先只退 CP；两者都退时 **CP → gateway**。旧 CP 会恢复历史直读行为。
- 本迁移不改 RBAC。CP 仍需 `tokens.go` 的 owned IPC Secret create/get/delete/watch，
  `reconcile.go` 的托管 Secret list、孤儿 get/update/清理；`renderer.go` 仍渲染 Secret 引用。
  不可删除整个 secrets rule，也不宣称 CP 已无 Secret 权限；若未来另做权限隔离，旧 CP
  回退前需恢复相应权限。详细读取契约见两份 OpenAPI。

## IPC v2 与会话退役升级窗口

此步骤只由获授权的集群操作者执行；本仓CI发布镜像，静态CP/GitOps变更仍在infra-gitops。新旧IPC互相拒绝，不依赖CP在停机时给自己升级worker，也不使用catalog fallback完成跨协议升级。

1. 先确认目标环境已部署无idle evaluator的CP（#209）。已确认CP session入口无实际消费者；关闭旧入口用途，不做临时会话补丁。按ADR0016先merge/CI绿/tag/release-retag，再准备GitOps bump；不要预引未发布tag。
2. 记录CP/GitOps原镜像与副本数，暂停相关Flux Kustomization的调谐（操作者填实际名字），停止CP并确认无旧写者。SQLite一致性备份：通过可访问DB卷的维护环境执行SQLite `.backup`，或停写并正确checkpoint WAL后备份；不得只复制活跃主文件。以下 `DB_BACKUP` 是维护环境可读的一致性备份路径，不是生产CP镜像内工具。
3. 从备份提取**DB管理的动态worker**身份与Deployment名，逐一保存实际容器名、旧镜像和副本数。不要按显示name、通配标签或GitOps静态worker清单猜测。所需工具：sqlite3、jq、kubectl；所有占位变量由操作者确认，禁止把凭据写入脚本/日志。

```bash
# 停旧CP前保存CP副本数；Flux先暂停，防自动扩回。
kubectl -n "$NS" get deploy "$CP_DEPLOYMENT" -o json > "$MAINT_DIR/cp-before.json"
kubectl -n "$NS" scale deploy "$CP_DEPLOYMENT" --replicas=0
# 确认CP Pod终止、无其它写者，然后在维护环境完成DB_BACKUP一致性备份。
sqlite3 -separator '|' "$DB_BACKUP" \
 'SELECT id,status,json_extract(k8s_refs_json,"$.deployment") FROM containers WHERE status != "deleting";' \
 > "$MAINT_DIR/workers.txt"
while IFS='|' read -r id status deployment; do
  test -n "$deployment" || { echo "incomplete refs: $id" >&2; exit 1; }
  kubectl -n "$NS" get deploy "$deployment" -o json > "$MAINT_DIR/$id-before.json"
  jq -e --arg id "$id" '.metadata.labels["app.kubernetes.io/managed-by"] == "agent-platform" and .metadata.labels["agentplatform.io/container-id"] == $id' \
    "$MAINT_DIR/$id-before.json" >/dev/null || exit 1
  # 由模板确认承载worker镜像的container名；现有worker为单容器，非单容器停下来人工核验。
  test "$(jq '.spec.template.spec.containers | length' "$MAINT_DIR/$id-before.json")" = 1 || exit 1
  container=$(jq -r '.spec.template.spec.containers[0].name' "$MAINT_DIR/$id-before.json")
  kubectl -n "$NS" set image "deployment/$deployment" "$container=$NEW_WORKER_IMAGE" || exit 1
  # set image不修改replicas、PVC、labels/selectors；明确核验原副本数不变。
  before=$(jq '.spec.replicas // 1' "$MAINT_DIR/$id-before.json")
  actual=$(kubectl -n "$NS" get deploy "$deployment" -o jsonpath='{.spec.replicas}')
  test "$before" = "$actual" || exit 1
  if test "$before" != 0; then kubectl -n "$NS" rollout status "deployment/$deployment" --timeout=300s || exit 1; fi
  test "$(kubectl -n "$NS" get deploy "$deployment" -o jsonpath='{.spec.template.spec.containers[0].image}')" = "$NEW_WORKER_IMAGE" || exit 1
done < "$MAINT_DIR/workers.txt"
```

4. 对running worker确认实际Pod image/imageID已升级；released必须保持0副本，仅确认Deployment模板，不要求不存在的hello。记录PVC UID与挂载不变，不删除/重新申请卷。部分失败保持CP停机，修复或执行下述配套回退；不把部分成功当成兼容。
5. 更新GitOps CP镜像及 `CONTROL_PLANE_WORKER_IMAGE_REPOSITORY` / `CONTROL_PLANE_WORKER_IMAGE_TAG`，使拼出的镜像等于 `NEW_WORKER_IMAGE`；恢复CP期望副本数及Flux调谐。新CP启动迁移10，确认schema版本、running worker IPC v2健康、status/catalog与鉴权旧session路径404。逐个released worker按需要wake，验v2 hello及PVC/原生历史仍在。只有运维通道healthy后才开放catalog激活；检查原生客户端另作记录，不把running当端到端证明。

### 配套回退

先停新CP/排除写者并再备份升级后的DB用于差异核对。按 `workers.txt` 和每个 `*-before.json` 用 `kubectl set image` 恢复旧worker镜像，保持当前需要的副本数、PVC和归属；零副本仍只改模板。恢复一致性升级前DB（不是goose Down冒充数据恢复），核对升级后container/config变动；将CP镜像、worker image env一并回退，再启旧CP。若回退到#209之前，启动前必须禁用恢复库中的idle策略。不要恢复原生PVC旧快照，不回滚Codex/Paseo历史和配对；无法安全对齐元数据差异时保持CP停机人工处理。

本节是操作步骤，不是live验收记录；实际tag、模板清单、备份、交叉版本与原生通道检查结果记录在实施issue。
