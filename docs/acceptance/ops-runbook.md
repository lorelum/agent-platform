# 运维手册——容器操作与 paseo 通道日常命令

> 来源：2026-09-16/17 paseo 暴露面入口切 Traefik（#139 / PR #141）的 live 实测沉淀。
> 命令均在 VPS（k3s 节点）执行；契约真源为 `openapi/openapi.yaml`，本文是运维速查不替代契约。
> 本次切换 live 验收结论：新建零操作接入 / 两 worker 并发 200 / release→502 隔离 /
> purge→404 / 手机实连成功（证据见 issue #139 评论）。

## 访问控制面 API（先拿 TOKEN 与地址）

```bash
TOKEN=$(kubectl -n agents get secret control-plane-secrets -o jsonpath='{.data.api-token}' | base64 -d)
CP=$(kubectl -n agents get svc control-plane -o jsonpath='{.spec.clusterIP}')
BASE="http://${CP}:8090"   # Service 8090 → 容器 8080；k3s 节点宿主可直连 ClusterIP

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

### release（停算力；幂等）

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/release"
# 已 released 再调 → 202（幂等，live 实测）；对 deleting 残留行调 → 409（正确拒绝）
```

### 唤醒

无独立端点：对 released 容器**发起 session start 自动唤醒**（Scale 1 重供给，ADR 0006）。
验证：`kubectl -n agents get pods -l worker=<id>` 重新 Running。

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

地址 `worker-<hex12>.lorelum.com`（hex12 = 容器 ID 去 `ctr-` 前缀；#166 一级化，
经 CF 橙云 `*` 通配 → Traefik 443）+
PASEO_PASSWORD（Secret `happy-secrets` 的 `paseo-password`）。**新建容器零操作**
（hostnames 自动派生，kube-dns 实时路由）。

### 通道错误码速查（ADR 0007 决策 6）

| 响应 | 含义 | 处置 |
| --- | --- | --- |
| `unknown paseo host`（404） | 前缀/格式不符，或 Service 已删（purge 后） | 核对 hex12；purge 后属预期 |
| `paseo worker unreachable`（502） | released（endpoints 空）或拨号失败 | wake 或排查 worker pod |
| `Invalid Host header` | daemon 白名单不含该域名 | 存量容器语义，见下 |

### 存量容器接入（hostnames 固化，供给链不回写）

daemon `config.json` 首启固化在 PVC、reconcile 不回写——切换/换域名后的存量容器需手动修补：

```bash
POD=$(kubectl -n agents get pod -l worker=<id> -o jsonpath='{.items[0].metadata.name}')
kubectl -n agents exec $POD -- sed -i 's/<老域名>/<新域名>/' /root/.paseo/config.json
kubectl -n agents delete pod $POD   # 重建重读配置
```

数据语义（live 实测）：`/workspace`、`/root/.codex`（会话）、`/root/.paseo`（配对）
三块 PVC 随容器 ID 走、pod 重建**不丢**；丢的只有容器层（手动 apt 安装、`/root` 散文件）。

## paseo 证书续期（90 天；日历建议每 2 个月）

证书：`*.lorelum.com`（Let's Encrypt，1Panel/lego 签发；**与 notify / headlamp
等既有服务共用**同一 Secret `tls-lorelum-com`——续期即全体受益）。⚠️ 本 VPS →
CF 权威 NS 的 UDP 53 丢包，lego 传播自检会 30 分钟超时——1Panel 申请项须保持勾选
**「跳过 DNS 校验」**（验证在 LE 服务端完成，不受影响，实测秒过）。

```bash
# ① 1Panel 证书已自动续期 → 重新导出到固定路径（tmp 可能被 1Panel 清理，
#    导出后 ls -l 核对时间戳是新的；目录没了就重新导出）
ls -l /opt/1panel/tmp/ssl/lorelum-certs/

# ② 覆盖集群 Secret（Traefik watch 自动热载，零重启）：
kubectl -n agents create secret tls tls-lorelum-com \
  --cert=/opt/1panel/tmp/ssl/lorelum-certs/fullchain.pem \
  --key=/opt/1panel/tmp/ssl/lorelum-certs/privkey.pem \
  --dry-run=client -o yaml | kubectl apply -f -

# ③ 验证线上真的换了（worker 子域或 notify 均可）：
echo | openssl s_client -connect worker-<hex12>.lorelum.com:443 \
  -servername worker-<hex12>.lorelum.com 2>/dev/null \
  | openssl x509 -noout -dates
# notAfter 应显示新的到期日（+90 天）
```

⚠️ 只跑 ② 而文件还是旧的 = 白跑（旧证书原样覆盖一遍）——① 的时间戳核对别省。
（历史：#139 线曾单管 `*.worker.lorelum.com` 证书 `tls-worker-lorelum-com`，
#166 一级化后随老线退役删除，退出续期清单。）
