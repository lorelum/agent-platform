# AP Sandbox 独立无网执行域部署与现场验证（切片 A2）

本目录交付 [总体设计 #576](https://github.com/lorelum/agent-platform/issues/576) 与 [A2 #578](https://github.com/lorelum/agent-platform/issues/578) 的独立无网执行域清单、证书引导与现场验证步骤。与 [deploy/self-hosted/](../kustomization.yaml) 完全独立，不与旧 Pi `agent-executions` / `collector` 混用，也不影响常驻 Worker。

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

## 5. 回退顺序

1. 停止 Sandbox 新接入；
2. 清理 `ap-sandbox` 内所有由 CP 创建的 `sbx-*` Pod（确认消失后再清 `sbx-*-tls` Secret）；
3. 卸载专属执行域：`kubectl delete -k deploy/self-hosted/sandbox`；
4. 按需清理 CP 命名空间 `sandbox-server-ca` / `sandbox-cp-client` Secret；全程不触碰旧 Pi 执行域与常驻 Worker 资源。
