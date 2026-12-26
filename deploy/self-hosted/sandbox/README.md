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
- `CONTROL_PLANE_SANDBOX_TEMPLATES_JSON`（严格 `@sha256:<64-hex>` 钉死 `linux/amd64` 模板镜像与 daemon 镜像，要求非 root 正整数 `uid`/`gid`，单档 `standard` 资源，`defaultNetwork` 支持 `none`（缺省）/ `gateway-only` / `internet` / `internet-gateway`）：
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

可选长任务配置（秒，需同时满足区间和 Exec ≤ TTL，非法值启动失败）：

| CP 环境变量 | 默认上限 | 可设范围 |
| --- | ---: | ---: |
| `CONTROL_PLANE_SANDBOX_MAX_TTL_SECONDS` | 7200 | 7200..28800 |
| `CONTROL_PLANE_SANDBOX_MAX_EXEC_TIMEOUT_SECONDS` | 3600 | 3600..25200 |

先升级持久化 CP（SQLite 58），再登记声明 `execMaxTimeoutSeconds` 的 v1 daemon digest。旧 CP 仍限 3600；旧 daemon 缺字段、旧已就绪行按 3600，显式非法声明拒绝就绪。`limits.ttlSeconds.max`、`limits.execTimeoutSeconds.max` 看部署，Ready 后看现场 `execMaxTimeoutSeconds`，不能只看协议号。部署收紧只限制新键，已受理的原键、预算与截止不变。请求默认 TTL/Exec/idle 仍为 1800/300/300，idle 最高 1800。详见[调用与交付指南](../../../docs/operations/sandbox.md)。

签发前检查服务端 CA 剩余超过 24h、双方 CA 和 CP 客户端叶证书覆盖截止。服务端叶证书 `NotAfter` 取截止后 1h、签发后 24h 较早者且受 CA 限制。Pod `ActiveDeadlineSeconds=ceil(remaining)+60s` 仅兜底，证书、Pod 宽限和网关授权都不延长 `deadlineAt`。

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

1. 应用包含 `gateway-exec` ClusterIP Service（仅 TCP `8082`）的 `deploy/self-hosted/base/llm-gateway.yaml`，以及包含 `ap-sandbox-allow-gateway-exec-8082`（按 `app.kubernetes.io/name=ap-sandbox` 与 `ap.sandbox/network In [gateway-only, internet-gateway]` 选择器匹配）的 `deploy/self-hosted/sandbox`（或自定义 CP 命名空间 overlay `deploy/self-hosted/sandbox/overlays/custom-cp-namespace-example`，同步替换 `RoleBinding` 与两条 `NetworkPolicy` 的 `namespaceSelector`）。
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
   - 模板可声明 `defaultNetwork` 为 `"none"`（缺省）、`"gateway-only"`、`"internet"` 或 `"internet-gateway"`；调用方可显式覆盖，最终模式按部署与当前 Caller 有效权限校验。非 `none` 模式均须钉死支持对应 `/v1/ready` 能力声明的 `ap-sandbox-daemon` digest（旧 daemon 仅兼容 `none`）。
3. **关闭模型能力与存量清理**：移除 `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP` 即可阻断所有新建含网关模式（`gateway-only` / `internet-gateway`）沙箱、排队出队及新的 `injectGateway=true` 执行；只要保留 `CONTROL_PLANE_GATEWAY_ADMIN_TOKEN`，CP 仍可继续撤销并清理存量含网关模式的现场。
4. **未决网关撤权**：若网关注册结果 `unknown` 或撤权暂时不可达，CP 不阻塞 Pod 与原 Secret 的物理清理，保留清理责任并在 `unresolved_since` 留痕，直至注册确认后撤权或到达 `deadlineAt`确认不再能准入后自动收口。

### 6.2 原生 Codex 联验（显式选择，不进入无网 smoke）

模板在 AP 仓外由部署者通过集群侧构建并登记镜像 digest。Template 配置只引用已构建镜像，不触发构建。固定 Codex 版本，提供 Git、Python 3、CA 与可执行的 `codex`；先确认非 root、只读根下能启动。网关管理面和执行面应指向同一实例，重启丢授权时不自动重签，已有现场仍能导出。调整 Caller 的模型或额度后使用新现场。

1. 通过 CP HTTP 创建 `network=gateway-only` 现场，等 Ready。把不依赖联网的 Python 故障项目上传至 `/work/workspace`，用不注入网关的普通 Exec 跑原始测试，确认是预期断言失败。只在本轮自定义 Skill 中写入独特的报告要求，不在 Prompt 或源码中泄露答案。
2. 将原生 `config.toml` 和 Skill 目录一起上传至 `/work/inputs/codex-home`。明确指定授权模型，Provider 使用 `base_url = "http://gateway-exec.example.internal:8082/v1"`、`wire_api = "responses"`、`requires_openai_auth = false`、`env_key = "AP_GATEWAY_TOKEN"`。以锁定版本原生选项使用 HTTP JSON POST 和 SSE，必要时指定本地模型目录。不要写入令牌。使用 `workspace-write`、`approval_policy = "never"`；若嵌套隔离被拒，记录阻塞，不提权或自动关闭隔离。
3. 在 `/work/workspace` 直接执行 `argv=["codex","exec","--json","--skip-git-repo-check","-"]`，`env.CODEX_HOME=/work/inputs/codex-home`、`injectGateway=true`，通过 `stdinBase64` 要求使用指定 Skill、修复源码、不改测试并在工作区内写报告。写前保存各类请求键，丢回执按原键查回。
4. 按 `sbx-<sandboxId>` 对照网关 `sandbox_exec_forward` 和原生事件，核对模型响应、工具调用与回传。网关响应头等待默认 60 秒，不等于入口上传超时。验证日志分片、导出工作区及清单摘要，不导出配置目录；检查报告标记和测试文件摘要，在独立隔离环境用原始测试验证修复。交付完成再删除，核对 Pod、实例 Secret 和授权回收。
5. 用可达对照验证 `gateway-only` 只通执行端口，拒绝真实管理/普通 Service 地址、公网和 TCP/UDP 53。对照 `none` 要直接测执行 Service IP，不能把无法解析当作端口隔离。
6. 记录镜像版本、资源预留和上限、采样间隔。按 Ready 空闲、启动、等模型、工具执行、退出后空闲及销毁采样，前后建议各 60 秒。优先看已有 cgroup v2 `cpu.stat`、`memory.current`、`memory.peak`、`memory.stat` 的 anon/file、`pids.current`、`pids.peak`、`pids.max`，辅以 kubelet stats。分开记录 `/tmp`、HOME（各 256 MiB）、`/work` 及共享镜像；报告回落、残留和缺测项，采样最大值仅是峰值下界，不为采样增加节点权限。

## 7. B2 受控公网出站与通用基座按任务装配（`internet` / `internet-gateway`，可选）

默认关闭；未设置 `CONTROL_PLANE_SANDBOX_INTERNET_ENABLED=true` 时，升级不改变既有 `none` / `gateway-only` 行为。**AP 只决定谁能选哪种网络模式以及 Pod 标签，集群和部署者负责实际能连到哪里。**

### 7.1 职责分工、Pod 标签契约与安全前提（先验证后启用）

- **Pod 标签契约**：CP 为每个 Sandbox Pod 写入 `app.kubernetes.io/name=ap-sandbox` 与 `ap.sandbox/network=<最终模式>`（`none` / `gateway-only` / `internet` / `internet-gateway`）。
- **AP 仓库基线不自带公网放行**：`deploy/self-hosted/sandbox/` 始终只保留默认双向拒绝、CP → daemon TCP `4701`、以及 `gateway-only` / `internet-gateway` → 指定 `llm-gateway-v2` TCP `8082`，不放行公网出站、不放行 DNS、不新增任何 Sandbox 用户 Ingress、NodePort 或宿主端口。
- **部署侧前置核对（未证明隔离前保持公网关闭）**：
  1. 先只读核对目标集群实际 CNI、地址族（IPv4/IPv6；**未防护的地址族绝不放行**）、Pod/Service CIDR、节点本地流量、DNS 路径、Ingress/VIP 与平台公网回流路径。
  2. **不能只靠 RFC1918 排除表、Pod 标签或静态渲染声明安全**：标准 Kubernetes `NetworkPolicy` 对本机节点有特殊处理，且地址转换（NAT）前后的匹配时机依赖具体 CNI；若标准 `NetworkPolicy` 不足，由部署者与节点运维在节点防火墙、CNI 或路由层补齐防护，不放宽共享安全基线。
  3. 仅放行必要 DNS 解析路径；若复用集群 CoreDNS，须评估并接受其隐含的集群内部名称可见性与 DNS 隧道外传风险。
  4. **诚实风险边界**：允许公网出站即意味着工作区代码、配置与在途临时凭据均可外传，单容器同 UID 不是凭据隔离边界。只对受控可信负载开放，安装阶段使用普通 Exec（`injectGateway: false`）不主动注入模型令牌；两种联网模式都不能替代严格离线评测。

### 7.2 目标集群前置对照验证（部署侧，启用开关前执行）

在外部 GitOps 清单为 `app.kubernetes.io/name=ap-sandbox` + `ap.sandbox/network In [internet, internet-gateway]` 配置实际公网出站与受控 DNS 后，先用隔离测试 Pod 与经授权的专用对照端点完成正反验证（仅测授权目标，不扫描内网，不读取敏感数据；未验证项须明确标出）：

1. **正向验证**：确认带 `internet` / `internet-gateway` 标签的隔离测试 Pod 可完成受控 DNS 解析并访问授权公网 HTTPS 端点。
2. **反向与对照验证**：使用**直接数值地址 + 正向对照**区分「策略拒绝」「DNS 解析失败」和「端口未监听」，逐项验证无越权路径可达：集群内 Pod/Service（含非授权端口 `:8080`/`:8081`）、其他 Sandbox 实例、Kubernetes API、Pod 所在宿主机节点、局域网/VPN 网段、云元数据端点、平台公网入口回流路径，以及所有未防护地址族。
3. **核对策略叠加**：核对集群中全部叠加生效的 `NetworkPolicy`（或 CNI 策略），确认 `none` 与 `gateway-only` 仍无公网与 DNS，且 `internet` 无法访问 `gateway-exec:8082`。

### 7.3 CP 启用配置、四模式权限矩阵与重启/撤权语义

目标集群前置验证通过后，再在 CP 开启配置：

| 最终模式 | 公网与受控 DNS（部署侧） | AP 模型授权与 `:8082` | 所需部署开关与 Caller 权限 |
| --- | --- | --- | --- |
| `none` | 否 | 否 | 无 |
| `gateway-only` | 否 | 是（沿用 B1 固定解析） | `CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP` + Caller `gateway` |
| `internet` | 是 | 否（不发令牌、无 `HostAliases`） | `CONTROL_PLANE_SANDBOX_INTERNET_ENABLED=true` + Caller `allowInternet: true` |
| `internet-gateway` | 是 | 是 | 以上两项均启用且 Caller 同时具备 `allowInternet: true` 与 `gateway` |

- **环境变量**：`CONTROL_PLANE_SANDBOX_INTERNET_ENABLED=true`（默认 `false`，非法布尔值 fail-closed 启动报错）。公网能力与 Gateway 独立，无 Gateway 部署可独立授权 `internet`。
- **Caller 配置**：在 `CONTROL_PLANE_SANDBOX_CALLERS_JSON`（仅来自集群 Secret）中为授权 Caller 增加 `"allowInternet": true`（默认 `false`，独立于 `gateway`）：
  ```json
  {
    "callerId": "caller-dev-b2",
    "tokens": ["<32+ byte secret token from cluster Secret>"],
    "maxActive": 2,
    "maxQueued": 8,
    "allowInternet": true,
    "gateway": {
      "models": ["gpt-5.4"],
      "maxRequests": 100,
      "maxConcurrent": 2
    }
  }
  ```
- **新请求校验顺序与能力视图**：依次检查所需公网部署开关（`422 SANDBOX_INTERNET_CAPABILITY_DISABLED`）→ 所需模型部署能力（`422 SANDBOX_MODEL_CAPABILITY_DISABLED`）→ Caller 全部所需权限（`403 SANDBOX_CAPABILITY_FORBIDDEN`），绝不静默降级。`GET /v1/sandbox/capabilities` 保留 `modelCapabilityEnabled`（不另增公网布尔值），`allowedNetworks` 仅列出当前 Caller 实际可用的模式组合。
- **模板默认与历史创建键兼容**：开发模板可将 `defaultNetwork` 设为 `internet` 或 `internet-gateway`，但**模板不授予权限**；部署关闭公网时，含新默认值的模板仍可正常启动、恢复，并接受调用方显式降级（如显式指定 `network: "none"` 或 `"gateway-only"`）。升级前已受理的 `createKey` 在模板默认值变化后仍按原 `RequestDefaults` 重放，变更有效模式同键返回 `409 SANDBOX_IDEMPOTENCY_CONFLICT`。
- **撤权与重启语义**：排队出队、`provisioning` 建 Pod 前及标 `ready` 前均重新核对部署开关与 Caller 权限（已尝试建 Pod 时先保留原 Pod UID、OOM 及早于截止的 kubelet 终态事实，再拒绝失权现场进入 `ready` 并转清理）。已处于 `ready` 的 `internet-gateway` 现场在关闭公网或撤销 Caller 公网权限后拒绝新的凭据注入；旧键重放和普通 Exec 不受此限制。不在线切网或追溯收回已交付的凭据，也不因关闭配置误阻塞日志读取、导出或删除；立即收回网络须显式 `DELETE`。
- **Daemon 版本配对**：旧版省略 `network` / `gatewayInjectionSupported` 的 daemon 仅兼容 `none`；`gateway-only`、`internet` 与 `internet-gateway` 均须使用支持对应 `/v1/ready` 声明的新版 `ap-sandbox-daemon` digest。

### 7.4 通用 Node 24 基座用户态安装、PATH 与临时目录约定

不按任务构建专用镜像，不引入工具安装器或模板构建器，直接复用通用 Node 24 基座并在 `/work` 下用户态按需装配：

1. **先核实通用基座依赖**：首次登记基座镜像前，先确认其中具备的 Node/npm、系统 CA 证书、Git、下载与解压工具（如 `curl`/`tar`/`gzip`）、Python、动态链接库、非 root 写入与可执行路径；不假定 `-slim` 镜像齐全，若缺基础系统依赖优先选择已有合适的通用开发基座。
2. **工具目录与 `PATH` 约定（不改 daemon 自身 PATH 或旧模板）**：
   - 新版 daemon 启动时预建 `/work/bin`、`/work/tools` 和 `/work/cache`。网络模式不决定 PATH；若模板未配置下述路径，使用绝对路径或在每次 Exec 显式设置 `env.PATH`。工具安装到 `/work/tools`，命令入口放到 `/work/bin`（`npm install -g --prefix /work/tools` 的可执行入口在 `/work/tools/bin`，项目本地安装则在 `/work/tools/node_modules/.bin`）。
   - 在通用开发模板的 `defaultEnv` 中**写出完整系统路径后追加** `:/work/bin:/work/tools/bin`（**不展开 `$PATH`**，保持系统命令优先、不隐式搜索项目目录，且允许单次 Exec 用 `env.PATH` 显式覆盖），并将大缓存与工具数据导向 `/work`（减少 HOME 压力；`TMPDIR` 固定为 `/tmp`，解压仍可能触及 256 MiB）：
     ```json
     {
       "name": "node24-dev-b2",
       "platform": "linux/amd64",
       "imageDigest": "registry.example.internal/sandbox/node24-dev@sha256:1111111111111111111111111111111111111111111111111111111111111111",
       "daemonImageDigest": "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
       "uid": 1000,
       "gid": 1000,
       "defaultWorkdir": "/work/workspace",
       "defaultNetwork": "internet-gateway",
       "resourceProfile": "standard",
       "defaultEnv": {
         "LANG": "C.UTF-8",
         "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/work/bin:/work/tools/bin",
         "XDG_CACHE_HOME": "/work/cache",
         "npm_config_cache": "/work/cache/npm",
         "XDG_DATA_HOME": "/work/tools/share"
       }
     }
     ```
   - 对大体积工具按需指定安装目录，例如 `UV_TOOL_BIN_DIR=/work/bin`、`GOPATH=/work/tools/go`（另设 `GOBIN=/work/bin`）、`BUN_INSTALL=/work/tools/bun`。检查实际命令入口，不能假定 XDG 变量覆盖所有工具。
   - `/work/tools`、`/work/bin`、`/work/cache` 不加入 Export 白名单，防止缓存与二进制污染导出结果；任务销毁时随 `/work` 卷一同释放，其他现场不可见。
   - 依赖与安全纪律：固定工具版本并核对发行包校验和；注意 CLI 安装本身不等于已完成第三方账号登录；安装阶段通过普通 Exec（`injectGateway: false`）执行，避免向安装脚本暴露模型令牌。

### 7.5 可重复联合实验步骤（B1 基线对照与 B2 动态装配）

1. **留存 B1 无公网基线**：先用相同通用基座（在上传限额与兼容性允许时离线交付同版本资产；若环境不同须标明不可直接比较项）、固定 Codex 版本、相同模型和等价任务，按 §6.2 跑通一次 `network=gateway-only` 对照记录。
2. **验证真实四模式网络矩阵**：分别创建 `none`、`gateway-only`、`internet`、`internet-gateway` 四个现场，核对：
   - `none`：公网、DNS 与 `:8082` 均不通，`injectGateway=true` 返 `422 SANDBOX_INJECT_GATEWAY_DISALLOWED`；
   - `gateway-only`：仅 `:8082` 通，公网与 DNS 不通；
   - `internet`：可正常下载公网固定版本包，但直连 `gateway-exec:8082` 被拒且 `injectGateway=true` 返 `422 SANDBOX_INJECT_GATEWAY_DISALLOWED`；
   - `internet-gateway`：普通 Exec 可下载且环境中无 `AP_GATEWAY_*`，仅 `injectGateway=true` Exec 注入凭据并可经 `:8082` 调用授权模型；确认无新增用户入站路径。
3. **先上传项目和配置，再通过普通 Exec 安装 Codex**（从未预装目标 CLI 的 `internet-gateway` 现场开始）：
   - 通过 Upload 上传无密钥原生 `config.toml`（指向 `http://gateway-exec.example.internal:8082/v1`、`wire_api = "responses"`、`requires_openai_auth = false`、`env_key = "AP_GATEWAY_TOKEN"`）、Skill 与项目至 `/work/inputs/codex-home` 和 `/work/workspace`。
   - 项目目录原子发布后可用默认 `cwd: "/work/workspace"`。以 `injectGateway: false` 执行 `npm install -g --prefix /work/tools @openai/codex@0.179.0`。如果必须先安装，请显式指定 `cwd: "/work"`，不要提前创建 `/work/workspace`，否则首次目录上传会因目标已存在而失败。
   - 发起**后续独立普通 Exec**直接按命令名 `argv=["codex","--version"]` 验证跨轮可用；再分别验证系统命令优先（`/work/bin` 同名脚本不覆盖 `/bin` 系统命令）以及单次 Exec 显式传 `env.PATH` 覆盖生效。
4. **让云端原生 Agent 按 Prompt 自行安装与使用额外工具**：
   - 通过 `injectGateway=true` 启动原生 Codex（`argv=["codex","exec","--json","--skip-git-repo-check","-"]`，`env.CODEX_HOME=/work/inputs/codex-home`）。Prompt 指定任务前置条件，例如「先在 `/work/bin` 或 `/work/tools` 安装固定版本 `uv`（校验发行包），再用它执行项目检查并输出报告」。
   - 通过分片日志中的原生工具调用事件、网关 `sandbox_exec_forward` 记录与 Export 导出成果交叉核验（**不以 `--version` 代替实际工具使用**）。
5. **采集资源、耗时与清理收口**：
   - 单列下载、解压、安装耗时，以及 `HOME`、`/tmp`、`/work` 磁盘增量（实测确认 `HOME`/`/tmp` 256 MiB 额度是否充足）、CPU/内存峰值与退出后回落。
   - 验证 Export 仅含工作区/产出，不包含 `/work/tools`、`/work/bin`、`/work/cache`；删除现场后核对 `kubectl -n ap-sandbox get pods,secrets` 无残留、网关授权已回收、集群无新任务镜像产生。

### 7.6 长轮次复验与证据边界（另行授权）

**历史样本，不是数小时证明。** `5954659b` 上 Node 24 Bookworm 普通 Exec 安装 Codex 0.179.0 和 Bun，一次安装约 39 秒，另有 Agent 实际安装使用 uv、Skill 修复及原始/隐藏测试通过的记录。同现场三个 Session、指定 ID 四轮 Resume，Kill 后该版本曾恢复被中断会话。真实 Codex 等待期间重启独立持久化 CP，报告约 10.32 秒恢复、原 Pod UID 不变、启动标记一次；无模型两轮各约 15 分钟、各 60 次心跳，第二轮重启 CP。不能合算连续 30 分钟，也不能外推节点、临时库或 Gateway 丢失后的恢复。

- **原生接入**：沿用 §7.5 一次安装，每轮显式 `CODEX_HOME=/work/inputs/codex-home`。联网首次插件缓存 `$CODEX_HOME/.tmp/plugins` 约 109 MiB，记录长期增长，避免争用 256 MiB HOME。登录 Shell 可能重置 PATH，使用绝对路径或用户自选 `.profile`，以 Agent 实际调用验证。按[接入指南 §4.1](../../../docs/operations/sandbox.md)用 `exec resume <原生会话ID>`、新键、新 `-o` 路径，按原键查回不是新一轮。逐轮导出校验，不导出整个 HOME。场外摘要盲验记忆、初始不预置目标配置、记录已恢复的失败工具事件。
- **隔离**：现场 `RuntimeDefault` 下 `unshare(CLONE_NEWUSER)` 返回 EPERM，能查询 Landlock ABI v6，节点 `unprivileged_userns_clone=1`；常驻 Worker 的 Unconfined/Unmasked 不构成单变量对照。受控可信样本经明确授权放宽 Codex 内层隔离后曾运行，不据此默认启用 `danger-full-access`，不提权、不改 sysctl、PSA 或 seccomp。不同 Session 同 UID，工具和安装脚本能读同权限文件，联网可外传；只交付本任务允许暴露的数据，安装不注入令牌。
- **网关**：安排 Recreate 部署不重启的窗口。ExecAuth 在进程内，重启后后续请求可能 401，不保证在途流，保留日志与可导出现场，不自动补签或重放。核对实际额度（每授权最多 10000 次、并发最多 32），不随时长扩大。首测并发 1 出现 429，报告记为转发前 `concurrency_limit_exceeded`，未独立保留原始拒绝码；无 `sandbox_exec_forward` 不能排除 `request_limit_exceeded`。并发 2 曾成功一轮，仅作受控起点，不改默认。固定其他变量，保存脱敏拒绝码和对应转发/上游状态，区分上游 429，不能断言请求重叠原因。
- **长测顺序**：独立持久化 CP、现场 28800、单轮 25200，先跑单次连续 **超过 3600 秒** 的普通 Exec（启动标记追加一次、定期写序号和时间），再按授权预算跑代表性 2–6h 真实 Agent。各自断开调用方并重启 CP，原键查回同 Exec ID、Pod UID、原截止，核对启动一次、心跳无缺号重复、结果可导出。记录版本、实际时长、最长已证时长及距 6h 的缺口；模拟、拆轮不计。另用可控输出验证单流 16 MiB 及 +1、累计 192 MiB 后继续排空与末尾文件，按 §4.1 做真实 CLI 成功和失败对照。
- **故障矩阵**：分别测主动 Kill、单轮超时、网关额度耗尽与授权失效，区分进程终态和模型错误，现场有效时查回并导出。短 TTL（如 60 秒、idle 设 120 秒）分别让运行、空闲、慢速下载跨绝对截止；另设 idle 30 秒反复 GET/读日志确认不续租。不得把中断下载当完整交付。验证同键同参不再派发、异参 409、跨 Caller 404，核对原 UID Pod、Secret 清理及撤权收敛。
- **网络与容量**：#590 继续跟踪。此前 RFC1918 仅模拟标签受限探针；用 CP 真建 `internet`、`internet-gateway`，分别以普通 Exec 对获准自有 `net-gap-echo` 做节点内网、局域网、同域其他现场的同组正反对照。对照也超时不能证明阻断，无 IPv6 路由记不适用；未证范围不开放给不可信用户。
- **资源与存储**：样本 Burstable，CPU request/limit 1/2 核，内存和临时存储各 2/4 GiB。九次执行后匿名约 10 MiB、文件缓存约 887 MiB、`/work` 约 754 MiB，匿名不等于总内存，工作卷 4 GiB 不另加到总预算。大项目按安装、编译、模型等待、退出采集 §6.2 指标及 Pod 总临时存储；获准后比较 2–3 现场错峰和同时初始化，记录调度等待、节流、PID、OOM/驱逐。无数据不降 requests 或扩卷。独立核实 CP 持久化和 Retain 卷归属，历史 Released 卷删除 PVC 不证明物理回收，另行授权处置。

## 8. 回退顺序

1. 停止 Sandbox 新接入；
2. 保留 CP 和网关管理权限，经 CP 删除现场，确认原 Pod、实例 Secret 和授权清理完成；
3. 卸载专属执行域：`kubectl delete -k deploy/self-hosted/sandbox`；
4. 按需清理 CP 命名空间 `sandbox-server-ca` / `sandbox-cp-client` Secret；全程不触碰旧 Pi 执行域与常驻 Worker 资源。
