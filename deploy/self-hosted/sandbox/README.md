# AP Sandbox 独立执行域部署与现场验证

本目录交付 [总体设计 #576](https://github.com/lorelum/agent-platform/issues/576) 与 [A2 #578](https://github.com/lorelum/agent-platform/issues/578) 的独立执行域清单（默认无网，可选模型网关）、证书引导与现场验证步骤。与 [deploy/self-hosted/](../kustomization.yaml) 完全独立，不与旧 Pi `agent-executions` / `collector` 混用，也不影响常驻 Worker。完整自托管部署前置、入口代理要求、黑盒验收（`cmd/sandbox-smoke`）与外部 HTTP 接入说明见 [AP Sandbox 部署与接入指南](../../../docs/operations/sandbox.md)（平台运维总入口见 [ops-runbook.md](../../../docs/operations/ops-runbook.md)）。

## 1. 部署执行域（先建域与配额，再做前置探针）

- 默认 CP 命名空间（`agent-platform`）：
  ```bash
  kubectl kustomize deploy/self-hosted/sandbox
  kubectl apply -k deploy/self-hosted/sandbox
  ```
- 自定义 CP 命名空间（如 `custom-cp`，**必须同步改 `RoleBinding` 主体命名空间与 `NetworkPolicy` `namespaceSelector`**）：
  ```bash
  kubectl kustomize deploy/self-hosted/sandbox/overlays/custom-cp-namespace-example
  ```
- **节点 `podPidsLimit`**：Kubernetes `ResourceQuota` 不限制单 Pod 进程数，请在目标执行节点 kubelet 配置显式 `podPidsLimit`（例如 `512`–`2048`）。

## 2. 目标节点 `ImageVolume` 真实执行前置探针（待目标集群联验）

沿用 [自托管指南](../../../docs/getting-started/self-hosting.md)，AP Sandbox 首期冻结单一布局：**Linux `amd64` + 可执行只读 `ImageVolume`**，将 `ap-sandbox-daemon` 静态镜像根挂至 `/opt/ap`（`/opt/ap/ap-sandbox-daemon`，`0555`），无运行时 `initContainer` 回退。

下列探针直接执行 `/opt/ap/ap-sandbox-daemon --version`（**不依赖模板自带 `/bin/sh`，也不以 `test -x` 代替内核真实 `execve`**），并声明完整 CPU/内存/临时盘 requests 与 limits 以满足 `ap-sandbox-quota`：

```bash
(
  set -eu
  DAEMON_IMAGE="ghcr.io/lorelum/agent-platform/ap-sandbox-daemon@sha256:<PINNED_DIGEST>"
  TEMPLATE_IMAGE="registry.example.internal/sandbox/template@sha256:<PINNED_DIGEST>"
  POD_NAME="ap-sandbox-preflight-$(date -u +%Y%m%d%H%M%S)-$$"
  CREATED=0
  cleanup() {
    if [ "$CREATED" -eq 1 ]; then
      kubectl -n ap-sandbox delete pod "$POD_NAME" --ignore-not-found
    fi
  }
  trap cleanup EXIT

  kubectl -n ap-sandbox create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ${POD_NAME}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  enableServiceLinks: false
  nodeSelector:
    kubernetes.io/os: linux
    kubernetes.io/arch: amd64
  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    fsGroup: 1000
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: check
      image: ${TEMPLATE_IMAGE}
      command: ["/opt/ap/ap-sandbox-daemon", "--version"]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      resources:
        requests:
          cpu: 100m
          memory: 64Mi
          ephemeral-storage: 64Mi
        limits:
          cpu: 500m
          memory: 256Mi
          ephemeral-storage: 256Mi
      volumeMounts:
        - name: daemon-bin
          mountPath: /opt/ap
          readOnly: true
  volumes:
    - name: daemon-bin
      image:
        reference: ${DAEMON_IMAGE}
        pullPolicy: IfNotPresent
EOF
  CREATED=1
  kubectl -n ap-sandbox wait --for=jsonpath='{.status.phase}'=Succeeded "pod/${POD_NAME}" --timeout=120s
  kubectl -n ap-sandbox logs "pod/${POD_NAME}"
)
```

## 3. 独立 Sandbox 证书引导、恢复与轮换

独立于常驻 Worker Bridge 的 `paseo-*` 证书；仅在 CP 命名空间落 `sandbox-server-ca` 与 `sandbox-cp-client`。**首次落集群务必在 `set -eu` 子 shell 中使用私有 `mktemp -d` 与 `kubectl create -f`（严禁用 `kubectl apply -f` 覆盖已有 CA，也禁止在脚本拒绝已有目录后继续执行旧目录清理或创建）**：

```bash
(
  set -eu
  umask 077
  WORKDIR="$(mktemp -d)"
  trap 'rm -rf -- "$WORKDIR"' EXIT
  bash deploy/self-hosted/sandbox/bootstrap-sandbox-certs.sh \
    --cp-namespace agent-platform \
    "$WORKDIR/certs"
  kubectl create -f "$WORKDIR/certs/sandbox-secrets.yaml"
)
```

- **防覆盖**：输出目录已存在时脚本直接失败退出；`set -eu` 阻断后续 `kubectl create -f`，`trap` 仅清理本次创建的私有 `$WORKDIR`；`kubectl create -f` 在 Secret 已存在时亦 fail-closed 拒绝覆盖。
- **冷启恢复**：CP 重启后从上述两个 CP Secret 重载信任材料（`serverCA` 剩余不足 24h 时仍允许加载以接回既有在途沙箱，同时拒绝签发新沙箱），经 K8s 核验原 Pod UID 与当前 IP 后接回在线沙箱。
- **轮换与排空**：轮换任一根 CA 前先停止 Sandbox 新建并排空现有 `ap-sandbox` 实例（确认 Pod 与 `sbx-*-tls` Secret 清零），再替换 CP 命名空间两个 Secret 并重启 CP。

## 4. 真实 CNI 正反验证与受限 Live Smoke（待目标集群联验）

1. **反向阻断（必须面向已确认监听的数值 IP，不能因 DNS 被阻或对端缺席/无监听而误判隔离生效）**：
   - 先在集群外/CP 侧取得真实监听目标的数值 IP 并**逐项核实其 Endpoint 就绪且实际可连**：`DNS_IP`（`kube-dns` ClusterIP `:53`）、`API_IP`（`kubernetes` ClusterIP `:443`）、`CP_IP`（`control-plane` ClusterIP `:8080`）、`GW_IP`（`llm-gateway` ClusterIP `:8080`）及外部已确认可达公网 IP `:443`。若某目标服务在当前集群尚未部署（例如网关缺席或无就绪 Endpoint），**不得**将其连接失败当作 CNI 隔离通过，须先就绪对端监听或用集群内已确认监听的目标补足实测。
   - 在 `ap-sandbox` 内拉起受限临时 Pod，直接向上述**数值 IP:端口**发起 TCP 连接，必须全部被 Egress 默认拒绝阻断（超时/拒绝），验证后立即删除测试 Pod。
   - 从非 CP 命名空间或 CP 命名空间内**不带 `app.kubernetes.io/name=control-plane` 标签**的 Pod 访问正在运行并监听 `:4701` 的沙箱 Pod IP，必须被 Ingress 策略阻断。
2. **受限 Live Smoke（不修改生产 distroless CP，也不向 `control-plane` Service 暴露未授权端点）**：
   - 本地交叉编译测试二进制：
     ```bash
     GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
       go test -c -o /tmp/sandbox-a2-smoke.test ./internal/controlplane/adapters/kubernetes
     ```
   - 在 CP 命名空间创建一次性测试 Pod（`serviceAccountName: control-plane`，标签 `app.kubernetes.io/name: control-plane` 以匹配 NetworkPolicy `podSelector`，并**显式设置恒失败的 `readinessProbe: { exec: { command: ["false"] } }`**，确保 `control-plane` Service 绝不把生产流量路由到该临时 Pod）。
   - 拷入并执行 `/tmp/sandbox-a2-smoke.test -test.v -test.run TestSandboxA2LiveSmoke`，传入环境变量：
     - `AP_SANDBOX_A2_LIVE_SMOKE=1`
     - `AP_SANDBOX_K8S_API_URL="https://kubernetes.default.svc"`
     - `AP_SANDBOX_K8S_TOKEN_FILE="/var/run/secrets/kubernetes.io/serviceaccount/token"`
     - `AP_SANDBOX_K8S_CA_FILE="/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"`
     - `AP_SANDBOX_CP_NAMESPACE="agent-platform"`、`AP_SANDBOX_EXEC_NAMESPACE="ap-sandbox"`
     - `AP_SANDBOX_TEMPLATE_IMAGE="...@sha256:..."`、`AP_SANDBOX_DAEMON_IMAGE="...@sha256:..."`
   - 完成后立即删除该临时测试 Pod，并核对 `kubectl -n ap-sandbox get pods,secrets` 无残留试验资源，常驻工作区不受影响。

## 5. CP 启用配置、Caller 轮换、排空与未决人工核对（切片 A3）

Sandbox 在 CP 侧默认关闭，独立于 `CONTROL_PLANE_EXECUTION_TOKEN`、旧 Pi 准入和 LLM 网关运行（纯 Sandbox 无网模式可无网关冷启动）。

### 5.1 最小启用环境变量

- `CONTROL_PLANE_SANDBOX_ENABLED=true`（需先配置 `CONTROL_PLANE_K8S_*`；执行域固定使用 `ap-sandbox`，不通过环境变量切换，且 CP/Worker 命名空间与准入命名空间不得为 `ap-sandbox`）
- `CONTROL_PLANE_SANDBOX_SERVER_CA_SECRET` / `CONTROL_PLANE_SANDBOX_CLIENT_SECRET`（默认 `sandbox-server-ca` / `sandbox-cp-client`，位于 CP 命名空间）
- `CONTROL_PLANE_SANDBOX_GLOBAL_MAX_ACTIVE`（默认 `8`）与 `CONTROL_PLANE_SANDBOX_GLOBAL_MAX_QUEUED`（默认 `32`）
- `CONTROL_PLANE_SANDBOX_CALLERS_JSON`（**仅来自集群 Secret**，JSON 数组，不入 Git/日志；每项须显式给出 `callerId`、至少一个 ≥32 字节且不与管理/旧执行/网关 Token 重复的 `tokens`、`maxActive` 与 `maxQueued`，`0` 表示永久禁止新受理）：
  ```json
  [
    {
      "callerId": "caller-bench-a",
      "tokens": ["<32+ byte secret token from cluster Secret>"],
      "maxActive": 4,
      "maxQueued": 16
    }
  ]
  ```
- `CONTROL_PLANE_SANDBOX_TEMPLATES_JSON`（严格 `@sha256:<64-hex>` 钉死 `linux/amd64` 模板镜像与 daemon 镜像，要求非 root 正整数 `uid`/`gid`，单档 `standard` 资源，离线 `none`）：
  ```json
  [
    {
      "name": "ubuntu-node-offline",
      "platform": "linux/amd64",
      "imageDigest": "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "daemonImageDigest": "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
      "uid": 1000,
      "gid": 1000,
      "defaultWorkdir": "/work/workspace",
      "defaultEnv": { "LANG": "C.UTF-8" }
    }
  ]
  ```

### 5.2 Caller 密钥轮换与排空

- **无损轮换（保留归属与幂等域）**：保持同一 `callerId` 不变，在集群 Secret 的 `tokens` 数组中先追加新密钥并重启 CP；调用方切至新密钥后，再移除旧密钥并重启 CP。原 Caller 的所有沙箱与 `createKey` 归属不变。
- **排空（升级不兼容协议、轮换 CA 或关闭 Sandbox 前）**：将 `CONTROL_PLANE_SANDBOX_GLOBAL_MAX_ACTIVE=0`（或将相关 Caller 的 `maxActive` 置 `0`）并重启 CP 阻断新受理；等待既有 `queued`/`provisioning`/`ready`/`terminating` 实例全部收敛为 `terminated`/`cancelled`，并核对 `kubectl -n ap-sandbox get pods,secrets -l app.kubernetes.io/name=ap-sandbox` 清零后再执行轮换或关闭。不对运行库执行 `goose down`。

### 5.3 未决清理记录（`unresolved_since`）安全人工核对与结案路径

若发生以下任一异常：创建 Secret/Pod 结果 `unknown` 且反复观测为 404、同名资源被外部非归属对象占用、已知 UID 对象丢失归属标签或 `ap.sandbox/creation-id` 变更、删除卡在 finalizer 或持续集群观察报错，CP **不会自动超时放行、不会重建、不会盲删异 UID 或失标对象、也不会提前释放活跃配额**，且不提供公开管理 API 绕过清理；CP 会输出脱敏告警并在 SQLite `sandboxes` 表持久记录 `unresolved_since` 与 `unresolved_detail`，进入低频巡检。

按以下顺序人工核对与结案（**严禁手动改 `state='terminated'` 释放预算，严禁跳过 `creation_id` 前置条件执行裸 SQL**）：

1. **停 CP 并备份 SQLite**（避免并发写入与误操作不可逆）：
   ```bash
   kubectl -n <cp-namespace> scale deploy/control-plane --replicas=0
   sqlite3 /data/control-plane.db ".backup '/data/control-plane.pre-disposition.db'"
   ```
2. **定位目标未决行并核对唯一 `id` 与精确 `creation_id`**（只读查询）：
   ```sql
   SELECT id, caller_id, state, pod_name, pod_op, pod_uid, pod_cleaned,
          secret_name, secret_op, secret_uid, secret_cleaned,
          creation_id, unresolved_since, unresolved_detail
   FROM sandboxes
   WHERE unresolved_since IS NOT NULL;
   ```
3. **核对集群现状与 apiserver 审计日志**：
   ```bash
   kubectl -n ap-sandbox get pod <pod_name> -o jsonpath='{.metadata.uid}{" "}{.metadata.labels}{"\n"}'
   kubectl -n ap-sandbox get secret <secret_name> -o jsonpath='{.metadata.uid}{" "}{.metadata.labels}{"\n"}'
   ```
   - 若对象实际存在且匹配该 `creation_id`（例如仅因临时故障或 finalizer 阻塞），修复集群侧阻塞后直接重启 CP，由 CP 自动按原 UID 回收并结案。
   - 若对象存在但不匹配归属标签/`creation_id`（外部冲突或同 UID 失标），严禁盲删；须先按集群安全事件流程核实归属后手工处理对象。
   - **仅当**集群对象不存在且 K8s apiserver 审计日志已证明该次 `unknown` 创建从未落盘、且已过足够窗口不可能迟到时，才执行第 4 步。
4. **仅将已证未创建的 `unknown` 项转为确定无资源（`rejected`），把后续清理与终结交还 CP**：
   - Pod 确认从未创建（`pod_op='unknown' AND pod_uid IS NULL`）：
     ```sql
     BEGIN IMMEDIATE;
     UPDATE sandboxes
     SET pod_op = 'rejected', pod_cleaned = 1,
         unresolved_since = NULL, unresolved_detail = NULL,
         updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
     WHERE id = '<sandbox_id>'
       AND creation_id = '<exact_creation_id>'
       AND state = 'terminating'
       AND pod_op = 'unknown'
       AND pod_uid IS NULL
       AND pod_cleaned = 0;
     -- 执行 SELECT changes(); 必须严格等于 1 才可 COMMIT，否则立即 ROLLBACK
     COMMIT;
     ```
   - Secret 确认从未创建（须先确认 `pod_cleaned = 1`，`secret_op='unknown' AND secret_uid IS NULL`）：
     ```sql
     BEGIN IMMEDIATE;
     UPDATE sandboxes
     SET secret_op = 'rejected', secret_cleaned = 1,
         unresolved_since = NULL, unresolved_detail = NULL,
         updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now')
     WHERE id = '<sandbox_id>'
       AND creation_id = '<exact_creation_id>'
       AND state = 'terminating'
       AND pod_cleaned = 1
       AND secret_op = 'unknown'
       AND secret_uid IS NULL
       AND secret_cleaned = 0;
     -- 执行 SELECT changes(); 必须严格等于 1 才可 COMMIT，否则立即 ROLLBACK
     COMMIT;
     ```
5. **拉起 CP 验证自动收尾**：恢复 `replicas=1` 后，CP 清理器将继续删除剩余已确认资源（如已知 `secret_uid`），确认清零后由 CP 自行置 `terminated`、起算 24h 保留并释放一次活跃配额。

## 6. B1 模型网关出口（`gateway-only`，可选）

默认关闭；未设置 `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP` 时，Sandbox 保持纯无网模式（`none`），不依赖 Gateway。

### 6.1 启用前提与配置

1. 应用包含 `gateway-exec` ClusterIP Service（仅 TCP `8082`）的 `deploy/self-hosted/base/llm-gateway.yaml`，以及包含 `ap-sandbox-allow-gateway-exec-8082` 的 `deploy/self-hosted/sandbox`（或自定义 CP 命名空间 overlay `deploy/self-hosted/sandbox/overlays/custom-cp-namespace-example`，同步替换 `RoleBinding` 与两条 `NetworkPolicy` 的 `namespaceSelector`）。
2. 为 CP 配置：
   - `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP=<gateway-exec ClusterIP>`（严格 IP 字面量；不开放 TCP/UDP 53，也不增加 Service 查询 RBAC。若 `gateway-exec` Service 更换 IP，需更新配置并重建受影响现场）
   - `CONTROL_PLANE_GATEWAY_ADMIN_URL`（默认 `http://gateway-admin-v2:8081`）与 `CONTROL_PLANE_GATEWAY_ADMIN_TOKEN`（来自集群 Secret）
   - 在 `CONTROL_PLANE_SANDBOX_CALLERS_JSON` 中仅为授权 Caller 增加可选 `gateway` 策略（仅 `responses` 协议，精确模型列表，禁空列表/通配符，`maxRequests` `1..10000`，`maxConcurrent` `1..32`）：
     ```json
     {
       "callerId": "caller-codex-b1",
       "tokens": ["<32+ byte secret token from cluster Secret>"],
       "maxActive": 2,
       "maxQueued": 8,
       "gateway": {
         "models": ["gpt-5.4"],
         "maxRequests": 100,
         "maxConcurrent": 2
       }
     }
     ```
   - 模板可声明 `defaultNetwork: "none"`（缺省）或 `"gateway-only"`；调用方可显式覆盖，最终模式按部署与当前 Caller 有效权限校验。`gateway-only` 模板必须钉死支持 B1 `/v1/ready` 能力声明的新版 `ap-sandbox-daemon` digest（旧 daemon 仅兼容 `none`）。
3. **关闭模型能力与存量清理**：移除 `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP` 即可阻断所有新建 `gateway-only` 沙箱、排队出队及新的 `injectGateway=true` 执行；只要保留 `CONTROL_PLANE_GATEWAY_ADMIN_TOKEN`，CP 仍可继续撤销并清理存量 `gateway-only` 现场。
4. **未决网关撤权**：若网关注册结果 `unknown` 或撤权暂时不可达，CP 不阻塞 Pod 与原 Secret 的物理清理，保留清理责任并在 `unresolved_since` 留痕，直至注册确认后撤权或到达 `deadlineAt`确认不再能准入后自动收口。

### 6.2 原生 Codex 联验（显式选择，不进入无网 smoke）

模板在 AP 仓外由部署者通过集群侧构建并登记镜像 digest。Template 配置只引用已构建镜像，不触发构建。固定 Codex 版本，提供 Git、Python 3、CA 与可执行的 `codex`；先确认非 root、只读根下能启动。网关管理面和执行面应指向同一实例，重启丢授权时不自动重签，已有现场仍能导出。调整 Caller 的模型或额度后使用新现场。

1. 通过 CP HTTP 创建 `network=gateway-only` 现场，等 Ready。把不依赖联网的 Python 故障项目上传至 `/work/workspace`，用不注入网关的普通 Exec 跑原始测试，确认是预期断言失败。只在本轮自定义 Skill 中写入独特的报告要求，不在 Prompt 或源码中泄露答案。
2. 将原生 `config.toml` 和 Skill 目录一起上传至 `/work/inputs/codex-home`。明确指定授权模型，Provider 使用 `base_url = "http://gateway-exec.example.internal:8082/v1"`、`wire_api = "responses"`、`requires_openai_auth = false`、`env_key = "AP_GATEWAY_TOKEN"`。以锁定版本原生选项使用 HTTP JSON POST 和 SSE，必要时指定本地模型目录。不要写入令牌。使用 `workspace-write`、`approval_policy = "never"`；若嵌套隔离被拒，记录阻塞，不提权或自动关闭隔离。
3. 在 `/work/workspace` 直接执行 `argv=["codex","exec","--json","--skip-git-repo-check","-"]`，`env.CODEX_HOME=/work/inputs/codex-home`、`injectGateway=true`，通过 `stdinBase64` 要求使用指定 Skill、修复源码、不改测试并在工作区内写报告。写前保存各类请求键，丢回执按原键查回。
4. 按 `sbx-<sandboxId>` 对照网关 `sandbox_exec_forward` 和原生事件，核对模型响应、工具调用与回传。网关响应头等待默认 60 秒，不等于入口上传超时。验证日志分片、导出工作区及清单摘要，不导出配置目录；检查报告标记和测试文件摘要，在独立隔离环境用原始测试验证修复。交付完成再删除，核对 Pod、实例 Secret 和授权回收。
5. 用可达对照验证 `gateway-only` 只通执行端口，拒绝真实管理/普通 Service 地址、公网和 TCP/UDP 53。对照 `none` 要直接测执行 Service IP，不能把无法解析当作端口隔离。
6. 记录镜像版本、资源预留和上限、采样间隔。按 Ready 空闲、启动、等模型、工具执行、退出后空闲及销毁采样，前后建议各 60 秒。优先看已有 cgroup v2 `cpu.stat`、`memory.current`、`memory.peak`、`memory.stat` 的 anon/file、`pids.current`、`pids.peak`、`pids.max`，辅以 kubelet stats。分开记录 `/tmp`、HOME（各 256 MiB）、`/work` 及共享镜像；报告回落、残留和缺测项，采样最大值仅是峰值下界，不为采样增加节点权限。

## 7. 回退顺序

1. 停止 Sandbox 新接入；
2. 保留 CP 和网关管理权限，经 CP 删除现场，确认原 Pod、实例 Secret 和授权清理完成；
3. 卸载专属执行域：`kubectl delete -k deploy/self-hosted/sandbox`；
4. 按需清理 CP 命名空间 `sandbox-server-ca` / `sandbox-cp-client` Secret；全程不触碰旧 Pi 执行域与常驻 Worker 资源。
