# 自托管部署指南（Kubernetes）

本指南覆盖 AgentPlatform 唯一官方支持的自托管路径：基于 [`deploy/self-hosted/`](../../deploy/self-hosted/) 的 Kustomize 清单，在单命名空间内运行单副本控制面、无状态 `llm-gateway-v2` 网关，以及按需启用的 `paseo-central` 组件。

---

## 官方支持范围

- **平台与架构**：仅支持 **Linux `amd64`** 节点与集群。
- **Kubernetes 能力要求**：集群与节点容器运行时必须支持只读 `ImageVolume` 及 `subPath`（含 AP Custom 所需的双非嵌套 `subPath`），且支持 User Namespaces（`hostUsers: false`）与 `procMount: Unmasked`（Codex/OMP 常驻 Worker 内层沙箱所需，非特权容器）。**本指南不提供也不承诺 `initContainer + emptyDir` 回退路径。**
- **控制面拓扑**：固定 **单副本**（`replicas: 1`、`strategy.type: Recreate`），SQLite 数据库持久化在 `/data` RWO PVC 上，运行身份固定 `runAsUser/runAsGroup/fsGroup: 1000`。**不支持高可用（HA）或多副本并发写入。**
- **模型网关**：`llm-gateway-v2` 单副本无状态运行，不挂载 PVC；全部路由与凭据保存在 `llm-gateway-secrets` Secret 中，由网关通过最小权限（`get/watch/patch` 单对象）热载。
- **Worker Bridge 信任与可选 `paseo-central` 组件**：Worker Bridge 信任材料（`CONTROL_PLANE_PASEO_EXPOSURE_ENABLED="true"` 与 mTLS 证书）是现代常驻组合的**必需**前置；`paseo-central` 客户端交互服务为**可选**组件，通过 Kustomize Component `components/paseo-central` 按需启用。官方 `paseo-central` 镜像以 `SKIP_WEB_UI=true` / `PASEO_WEB_UI_ENABLED=false` 构建，**仅提供 Paseo 客户端 `/ws` 接入与 Worker 路由，不提供内置 Paseo Web UI**；AgentPlatform Web 控制台由 `control-plane` 的 `:8080` 独立提供。
- **存储供给**：集群**必须有可工作的默认 `StorageClass`**（支持 `ReadWriteOnce` 动态供给），供控制面在运行时动态创建 Worker PVC（动态模板不写死 `storageClassName`）。静态 PVC（`control-plane-data` / `paseo-central-data`）可在 overlay 中另行指定其他 `storageClassName`，但**不能借此替代集群默认 `StorageClass`**。

---

## 前置校验：验证集群支持 `ImageVolume` + `subPath`

新建 Worker 即使只选择 Codex，也需要可执行的只读 `image` 卷和 `subPath`。Codex、OMP 各自挂载固定镜像中的程序目录；启用 AP Custom 时，OMP 还会追加第二个非嵌套 `subPath`。请不要只凭 Kubernetes 版本号判断，用一次性探测 Pod 验证节点与容器运行时能运行 Codex、挂载 OMP 双子路径并支持 `hostUsers: false`：

```bash
NAMESPACE="agent-platform"   # 如需部署到其他命名空间，同步修改此处与后续命令
RELEASE_TAG="baseline-v2.69" # 替换为目标 GitHub Release tag

kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

kubectl -n "${NAMESPACE}" apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ap-imagevolume-preflight
spec:
  restartPolicy: Never
  hostUsers: false
  automountServiceAccountToken: false
  containers:
    - name: check
      image: ghcr.io/lorelum/agent-platform/resident-worker:${RELEASE_TAG}
      securityContext:
        seccompProfile:
          type: Unconfined
        appArmorProfile:
          type: Unconfined
        procMount: Unmasked
      command: ["/bin/sh", "-ec"]
      args:
        - |
          /opt/agents/codex/node_modules/.bin/codex --version
          test -x /opt/agents/omp/bin/omp
          test -d /opt/agents/omp-custom/runner
          echo "preflight-ok"
      volumeMounts:
        - name: codex-program
          mountPath: /opt/agents/codex
          subPath: opt/agent-assets/codex
          readOnly: true
        - name: omp-program
          mountPath: /opt/agents/omp
          subPath: opt/agent-assets/omp
          readOnly: true
        - name: omp-program
          mountPath: /opt/agents/omp-custom/runner
          subPath: opt/agent-assets/omp-custom/runner
          readOnly: true
  volumes:
    - name: codex-program
      image:
        reference: ghcr.io/lorelum/agent-platform/codex-assets:${RELEASE_TAG}
        pullPolicy: IfNotPresent
    - name: omp-program
      image:
        reference: ghcr.io/lorelum/agent-platform/omp-assets:${RELEASE_TAG}
        pullPolicy: IfNotPresent
EOF

kubectl -n "${NAMESPACE}" wait --for=jsonpath='{.status.phase}'=Succeeded pod/ap-imagevolume-preflight --timeout=120s
kubectl -n "${NAMESPACE}" logs pod/ap-imagevolume-preflight
kubectl -n "${NAMESPACE}" delete pod/ap-imagevolume-preflight
```

看到 `preflight-ok` 后再继续部署。若 Pod 停留在 `CreateContainerConfigError` / `Failed` 或被准入拒绝，请先确认 kube-apiserver 与 kubelet 已启用 `ImageVolume` 与 `UserNamespacesSupport` 特性、节点容器运行时支持 OCI image volume + `subPath` 且内核支持非特权用户命名空间。

**官方发布镜像支持匿名拉取**，默认无需登录镜像仓库或配置 `imagePullSecrets`。

- **镜像加速（可选）**：控制面会校验 `resident-candidate.json` 中的 `ghcr.io/lorelum/agent-platform/` 镜像引用。请使用保留原始引用的节点级透明 Registry Mirror，不要改写候选中的 Worker 镜像仓库地址。
- **私有仓库或代理认证（可选）**：仅当拉取需要认证时，才需在目标命名空间中为相应 ServiceAccount 配置只读 `imagePullSecrets`。`default` 用于探测 Pod、`ap-accounts-init`、`paseo-central` 和常驻 Worker；控制面和网关分别使用 `control-plane` 和 `llm-gateway-v2`。

---

## 部署与离线初始化顺序

> 严格遵守控制面 SQLite 单写者契约（见 [`cmd/control-plane/accounts.go`](../../cmd/control-plane/accounts.go)）：**执行 `accounts-init` 时不得有任何运行中的 `control-plane` Pod 挂载或打开 `/data/control-plane.db`**。平台不设默认密码，也不在后台自动创建管理员。

### 1. 定制 `deploy/self-hosted/kustomization.yaml`

编辑 [`deploy/self-hosted/kustomization.yaml`](../../deploy/self-hosted/kustomization.yaml)：

1. 将 `images:` 中的 `newTag` 统一改为目标 GitHub Release 的 `baseline-vX.Y` 标签（例如 `baseline-v2.69`）。
2. 如需部署到非默认命名空间，同步修改顶层 `namespace:`（`base/kustomization.yaml` 刻意不包含 `namespace.yaml`，不会额外创建多余的 `agent-platform` 命名空间）。
3. 取消 `patches:` 注释，将 `CONTROL_PLANE_PASEO_DOMAIN_SUFFIX` 改为你的多标签小写域名后缀（例如 `agent.example.com`；与下一步 `bootstrap-certs.sh --domain` 一致）。
4. 如需接入 Paseo 原生客户端（桌面端/移动端），取消 `components: [components/paseo-central]` 注释；若仅使用 AP Web 控制台、Codex/OMP 装配或 AP Custom Agent Run，可先保持注释，日后再启用。

### 2. 生成 mTLS 证书并准备业务 Secret

所有 Secret 必须在仓库外部目录生成与保存，**切勿提交到 Git**。

确认目标命名空间已存在（若已完成上方前置校验，该命名空间已经存在；以下命令均为幂等操作，可直接使用同一 `${NAMESPACE}` 变量）：

```bash
NAMESPACE="${NAMESPACE:-agent-platform}"
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
```

生成全部 6 组 mTLS Secret（三个独立根 CA：Admission CA、Worker Signing CA、Bridge Client CA，严格满足控制面和 Worker Bridge 的 SPIFFE URI SAN、DNS SAN、EKU 与独立 CA 校验）：

```bash
CERT_DIR="/tmp/ap-self-hosted-certs"
DOMAIN="agent.example.com"

bash deploy/self-hosted/bootstrap-certs.sh \
  --namespace "${NAMESPACE}" \
  --domain "${DOMAIN}" \
  "${CERT_DIR}"

kubectl apply -f "${CERT_DIR}/secrets.yaml"
```

> `bootstrap-certs.sh` 默认 `umask 077` 且不会覆盖已存在的目标目录；若需重新生成，请先妥善备份或清理旧目录。

再复制业务 Secret 模板到仓库外路径并填入随机令牌：

```bash
cp deploy/self-hosted/base/secrets.yaml.example /tmp/ap-business-secrets.yaml
chmod 600 /tmp/ap-business-secrets.yaml
```

按以下规则填写 `/tmp/ap-business-secrets.yaml`：

- `control-plane-secrets.stringData.api-token`：至少 32 字节随机字符串（独立管理自动化 Bearer，绑定初始化管理员，不用于浏览器登录）。
- `control-plane-secrets.stringData.gateway-admin-token` 与 `llm-gateway-secrets.stringData.admin-token`：填入**相同**的随机字符串（网关启动必填，缺省即 fail-closed 退出）。
- `llm-gateway-secrets.stringData.upstream-base-url` 与 `upstream-api-key`：可同时留空，启动后再在控制台配置；如提前填写，两键须成对有效且符合 [ADR 0028](../adr/0028-cluster-http-upstreams.md)（仅 origin、无 path/query；公网仅 `https://` 443，集群内服务可为 `http://<svc>.<ns>.svc.cluster.local:80|3000`）。

应用业务 Secret：

```bash
kubectl -n "${NAMESPACE}" apply -f /tmp/ap-business-secrets.yaml
```

### 3. 先创建 `control-plane-data` PVC（此时不启动控制面）

首次部署不要先启动 `control-plane` 再缩容，也不要在没有消费者 Pod 时强制等待 PVC `Bound`（否则在 `volumeBindingMode: WaitForFirstConsumer` 存储类下会一直 `Pending` 超时）。先只创建 PVC，由下一步的 `accounts-init` Pod 作为首个消费者触发卷绑定并离线初始化：

```bash
kubectl -n "${NAMESPACE}" apply -f deploy/self-hosted/base/control-plane-pvc.yaml
```

> 若在自定义 overlay 中改写了 `control-plane-data` 的 `storageClassName` 或容量，请在此步应用对应的 PVC 清单后再执行第 4 步。

### 4. 离线初始化管理员账号

在确认尚无运行中的 `control-plane` Pod 后，用同一版本的 `control-plane` 镜像启动一次性离线初始化 Pod，通过 **stdin** 传入初始管理员密码（12–72 个 UTF-8 字节；切勿把密码写进命令行参数、镜像配置或 shell 历史）。该 Pod 会自动触发 `WaitForFirstConsumer` PVC 绑定并写入 `/data/control-plane.db`：

```bash
RELEASE_TAG="baseline-v2.69"
read -r -s -p "Initial admin password (12-72 bytes): " ADMIN_PASSWORD
echo

printf '%s\n' "${ADMIN_PASSWORD}" | kubectl -n "${NAMESPACE}" run ap-accounts-init \
  --rm -i --restart=Never \
  --image="ghcr.io/lorelum/agent-platform/control-plane:${RELEASE_TAG}" \
  --overrides='{
    "spec": {
      "automountServiceAccountToken": false,
      "securityContext": {
        "runAsNonRoot": true,
        "runAsUser": 1000,
        "runAsGroup": 1000,
        "fsGroup": 1000,
        "seccompProfile": { "type": "RuntimeDefault" }
      },
      "containers": [{
        "name": "ap-accounts-init",
        "image": "ghcr.io/lorelum/agent-platform/control-plane:'"${RELEASE_TAG}"'",
        "stdin": true,
        "stdinOnce": true,
        "args": ["accounts-init", "--db", "/data/control-plane.db", "--username", "admin"],
        "securityContext": {
          "allowPrivilegeEscalation": false,
          "readOnlyRootFilesystem": true,
          "capabilities": { "drop": ["ALL"] }
        },
        "volumeMounts": [{
          "name": "data",
          "mountPath": "/data"
        }]
      }],
      "volumes": [{
        "name": "data",
        "persistentVolumeClaim": { "claimName": "control-plane-data" }
      }]
    }
  }'

unset ADMIN_PASSWORD
```

看到 `account operation completed; restart CP before accepting requests` 即表示初始化完成。重复执行 `accounts-init` 会返回冲突且不会覆盖既有管理员；日后若忘记密码，停 CP 后按[账号与资源归属运维](../operations/accounts-and-access.md#忘记管理员密码离线恢复)执行离线 `accounts-recover`。

> **Windows stdin 编码注意**：`control-plane` 会自动剥离 stdin 开头的前导 UTF-8 BOM，但仍建议传入无多余空白的纯 UTF-8 字节流。

### 5. 下发完整清单并启动 Control Plane、LLM Gateway（及可选 `paseo-central`）

```bash
kubectl apply -k deploy/self-hosted
kubectl -n "${NAMESPACE}" rollout status deployment/control-plane --timeout=120s
kubectl -n "${NAMESPACE}" rollout status deployment/llm-gateway-v2 --timeout=120s
# 若启用了 components/paseo-central：
# kubectl -n "${NAMESPACE}" rollout status deployment/paseo-central --timeout=120s
```

核验基础健康探针：

```bash
kubectl -n "${NAMESPACE}" get pods,svc,pvc
```

### 6. 访问 Web 控制台并验证管理员登录

通过端口转发本地访问（生产环境由部署方自行配置 Ingress 与 TLS 指向 `control-plane:8080`）：

```bash
kubectl -n "${NAMESPACE}" port-forward svc/control-plane 8080:8080
```

在浏览器打开 `http://127.0.0.1:8080`，使用第 4 步初始化的 `admin` 与密码登录，确认可进入控制台主界面且 `/readyz` 返回 `{"status":"ready"}`。

### 7. 下载并登记 `resident-candidate.json`

从目标 GitHub Release（或对应 tag 发布 CI artifact）下载完整候选文件 `resident-candidate.json`（不要手工拼装镜像 tag 或能力字段）。

方式 A（控制台）：在「运行资产 → 登记候选」粘贴 `resident-candidate.json` 全文并提交。

方式 B（管理 API，使用第 2 步写入 `control-plane-secrets` 的 `api-token`）：

```bash
curl -fsS -X PUT \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  -H "Content-Type: application/json" \
  --data-binary @resident-candidate.json \
  http://127.0.0.1:8080/v1/resident-candidate

curl -fsS \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  http://127.0.0.1:8080/v1/resident-candidate
```

### 8. 配置模型提供商 / LLM 网关上游

若第 2 步未在 `llm-gateway-secrets` 中预填上游，在控制台「模型网关」中填写 `responses` 协议槽（以及按需填写 `chat` / `messages` 槽）的 `upstreamBaseURL` 与 `apiKey`，保存后刷新确认网关状态为 `synced` 且上游模型列表可读。

也可通过控制面或网关管理 API 写入（示例为经控制面代理查看）：

```bash
curl -fsS \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  http://127.0.0.1:8080/v1/gateway/overview
```

### 9. 完成创建 Worker 前的必选配置

创建常驻 Worker（`POST /v1/containers`）前，需先在控制台「配置与接入」完成以下必选前置项（缺失会返回 `422 CONFIG_INVALID`）：

1. **GitHub 连接授权（必选）**：在「配置与接入 → GitHub 连接」完成 GitHub OAuth Device Flow 授权并保存配置（创建 Worker 时 `githubConfigId` 为必填；这就是控制面清单挂载独立内存 `/dev/shm` 的原因）。
2. **OMP 模型配置（启用 OMP / AP Custom 时必选）**：在「配置与接入 → OMP 配置」新建至少一份模型配置（`ompConfigId`）。
3. **Codex Catalog Profile（启用 Codex 时必选）**：在「配置与接入 → Codex 模型目录」新建一份绑定到已配置具名网关上游分组的 Catalog Profile（`catalogProfileId`）。

### 10. 创建首个 Worker 并完成 `release → wake` 持久化核验

1. 在控制台创建一个常驻 Worker（例如选择 Codex，或同时选择 OMP / AP Custom；**注意 AP Custom 必须在创建时勾选，创建后不可补开**），等待状态进入 `running` 且 Pod Ready。
2. 通过 `kubectl -n "${NAMESPACE}" get deploy,pods,pvc,svc,secrets` 确认该 Worker 对应的 Deployment、Service、角色 PVC（如 `<id>-workspace`、`<id>-codex`、`<id>-omp-state`、`<id>-paseo`、`<id>-worker-content`）以及按 Pod UID 动态签发的 `<id>-bridge-tls` Secret 已就位。
3. 在 Worker 工作区写入一个标记文件以验证持久化（仅用于部署验收）：
   ```bash
   WORKER_ID="<ctr-xxxxxxxxxxxx>"
   kubectl -n "${NAMESPACE}" exec "deploy/${WORKER_ID}" -- sh -c 'echo persist-check > /workspace/.ap-self-host-check'
   ```
4. 在控制台对该 Worker 执行 **Release**（释放），确认其 Deployment 缩容为 `0` 副本而 PVC 与 Secret 保留。
5. 执行 **Wake**（唤醒），待新 Pod Ready 后再次核对标记文件仍在：
   ```bash
   kubectl -n "${NAMESPACE}" exec "deploy/${WORKER_ID}" -- cat /workspace/.ap-self-host-check
   ```
   核验通过后清理该测试文件。

若启用了 `components/paseo-central` 并需要外部 Paseo 客户端直连：

- 在部署方自己的 Ingress 控制器（例如 Traefik / NGINX）中为 `*.<domain>` 配置通配路由转发到 `paseo-central:6767`（HTTPS 后端，使用 `bootstrap-certs.sh` 输出的 `pki/admission-ca.crt` 校验后端证书，或将 `paseo-central-listener` 替换为由 cert-manager 签发的证书）。
- 在控制台中打开目标 Worker 详情的「连接信息」，复制实例域名 `ctr-<hex12>.<domain>` 与独立连接密码在 Paseo 客户端配对。

> **清理测试部署提示**：若你是在临时命名空间试用部署且集群 `StorageClass` 采用 `ReclaimPolicy: Retain`（例如常见 `local-path` 配置），`kubectl delete namespace` 之后请顺手执行 `kubectl get pv` 检查并清理对应处于 `Released` 状态的遗留 PV。

---

## 常见问题排查

| 现象 | 常见原因 | 排查与处理 |
| --- | --- | --- |
| 探测 Pod 或 OMP Worker 报 `ImageVolume` / `subPath` 挂载失败 | 集群未开启 `ImageVolume`，或节点容器运行时版本不支持只读镜像卷或双 `subPath` | 重新运行前置探测 Pod 并 `kubectl describe pod`，按节点运行时文档升级或启用 `ImageVolume`；本路径不支持降级回退 |
| Worker Pod 无法调度或启动报 `hostUsers` / `procMount: Unmasked` 被拒绝 | 集群未启用 User Namespaces 或 PodSecurity / 准入策略拦截了非特权沙箱配置 | 确认节点内核与 kubelet 支持 `hostUsers: false`，并在该命名空间放行 Worker 模板的非特权 `procMount: Unmasked` 与 `Unconfined` seccomp/AppArmor |
| `control-plane` 启动退出并报 `configure resident Worker trust` 或 `load CP admission TLS` | 缺少 6 组 mTLS Secret、证书命名空间不匹配，或 `paseo-worker-ca` 与 `paseo-worker-probe` 的 `ca.crt` 共用了同一根 CA | 核对 6 个 Secret 均在当前命名空间并检查 `CONTROL_PLANE_PASEO_DOMAIN_SUFFIX` 格式。**仅在首次部署且尚未创建 Worker 时**，可用 `bootstrap-certs.sh` 重新生成并完整应用；**已有 Worker 的集群切勿直接重新生成并覆盖现有 Secret**（会替换全部 3 个信任根导致存量 Worker / Central 失联），应优先恢复原有 CA 与证书材料，或按[常驻环境与 Paseo 运维](../operations/resident-and-paseo.md)执行证书轮换 |
| 创建 Worker 报 `422 CONFIG_INVALID` | 缺少 GitHub 连接授权、OMP 模型配置或 Codex Catalog Profile | 先完成第 9 步对应的 GitHub OAuth Device Flow 授权、OMP 配置或绑定具名上游分组的 Codex Catalog Profile 后再创建 |
| 创建 Worker 报 `409 Conflict: resident combination requires Central Paseo` | 关闭了 `CONTROL_PLANE_PASEO_EXPOSURE_ENABLED` 但登记了包含 `workerTerminalVersion` 等能力字段的新版 `resident-candidate.json` | 保持 `control-plane-config` 中 `CONTROL_PLANE_PASEO_EXPOSURE_ENABLED="true"` 并配置有效域名后缀与 mTLS Secret |
| `accounts-init` 报错或登录仍失败 | 执行 `accounts-init` 时 `control-plane` 未缩容至 `0`、PVC 权限不是 `1000:1000`，或密码不在 12–72 UTF-8 字节范围内 | 先将 `control-plane` 缩容为 `0` 并确认 Pod 已删除；核对 PVC `fsGroup: 1000`；用 12–72 字节密码重新执行（若已初始化过则改用 `accounts-recover`） |
| `llm-gateway-v2` 启动退出（CrashLoopBackOff） | `llm-gateway-secrets` 不存在、`admin-token` 为空、只配了 `upstream-base-url`/`upstream-api-key` 其中一半，或上游 URL 违反 ADR 0028（带 path、非 443 https 或非集群 DNS http） | 查看 `kubectl -n "${NAMESPACE}" logs deploy/llm-gateway-v2` 原始报错，补齐 `admin-token` 并修正上游配置；如使用集群 ClusterIP 形式的 HTTP 上游，按需配置 `GATEWAY_CLUSTER_SERVICE_CIDRS` |
| 控制面访问网关返回 `401` 或 `503` | `control-plane-secrets` 的 `gateway-admin-token` 与 `llm-gateway-secrets` 的 `admin-token` 不一致 | 核对两处 Secret 的值完全一致且无首尾空白；更新 `control-plane-secrets` 后重启 `control-plane` Pod |
| PVC 长期停留在 `Pending` | 集群缺少可用的默认 `StorageClass`、卷供给器不可用，或 `WaitForFirstConsumer` 模式下尚无消费 Pod | 检查 `kubectl get storageclass`（确认存在且仅有一个可工作的默认 `StorageClass`，动态创建的 Worker PVC 强依赖它）与 `kubectl -n "${NAMESPACE}" describe pvc`；`WaitForFirstConsumer` 模式下 `control-plane-data` 会在第 4 步 `ap-accounts-init` 调度时自动绑定 |

---

## 延伸阅读

- [文档导航](../README.md)
- [首次自定义 Agent Run 指南](first-agent-run.md)
- [运维总入口](../operations/ops-runbook.md)
- [账号与资源归属运维](../operations/accounts-and-access.md)
- [常驻环境与 Paseo 运维](../operations/resident-and-paseo.md)
- [控制面存储升级与恢复](../operations/storage-upgrades.md)
