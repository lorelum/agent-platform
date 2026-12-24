# AP Sandbox 独立无网执行域部署与现场验证（切片 A2）

本目录交付 [总体设计 #576](https://github.com/lorelum/agent-platform/issues/576) 与 [A2 #578](https://github.com/lorelum/agent-platform/issues/578) 的独立无网执行域清单、证书引导与现场验证步骤。与 [deploy/self-hosted/](../kustomization.yaml) 完全独立，不与旧 Pi `agent-executions` / `collector` 混用，也不影响常驻 Worker。

## 1. 节点与运行时前置要求（单一定型 `ImageVolume` 布局）

沿用 [自托管指南](../../../docs/getting-started/self-hosting.md)，AP Sandbox 首期冻结单一布局：**Linux `amd64` 节点 + 可执行只读 `ImageVolume`**，将 `ap-sandbox-daemon` 静态镜像根只读挂载到 `/opt/ap`（`/opt/ap/ap-sandbox-daemon`，`0555` 非 root 可执行），**不提供运行时 `initContainer` 回退**。

- **节点 `podPidsLimit`**：Kubernetes `ResourceQuota` 不限制单 Pod 进程数，请在目标执行节点 kubelet 配置显式 `podPidsLimit`（例如 `512`–`2048`）防止 fork 炸弹耗尽节点 PID。
- **一次性节点 `ImageVolume` 可执行前置探针（待目标集群现场联验）**：

```bash
DAEMON_IMAGE="ghcr.io/lorelum/agent-platform/ap-sandbox-daemon@sha256:<PINNED_DIGEST>"
TEMPLATE_IMAGE="registry.example.internal/sandbox/template@sha256:<PINNED_DIGEST>"

kubectl -n ap-sandbox apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ap-sandbox-layout-preflight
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
      command: ["/bin/sh", "-ec", "test -x /opt/ap/ap-sandbox-daemon && test -w /work && test ! -e /work/workspace && echo layout-ok"]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: daemon-bin
          mountPath: /opt/ap
          readOnly: true
        - name: work
          mountPath: /work
  volumes:
    - name: daemon-bin
      image:
        reference: ${DAEMON_IMAGE}
        pullPolicy: IfNotPresent
    - name: work
      emptyDir:
        sizeLimit: 64Mi
EOF

kubectl -n ap-sandbox wait --for=jsonpath='{.status.phase}'=Succeeded pod/ap-sandbox-layout-preflight --timeout=120s
kubectl -n ap-sandbox logs pod/ap-sandbox-layout-preflight
kubectl -n ap-sandbox delete pod/ap-sandbox-layout-preflight
```

## 2. 渲染与部署执行域

- 默认 CP 命名空间（`agent-platform`）：
  ```bash
  kubectl kustomize deploy/self-hosted/sandbox
  kubectl apply -k deploy/self-hosted/sandbox
  ```
- 自定义 CP 命名空间（如 `custom-cp`，**必须同步改 `RoleBinding` 主体命名空间与 `NetworkPolicy` `namespaceSelector`**）：
  ```bash
  kubectl kustomize deploy/self-hosted/sandbox/overlays/custom-cp-namespace-example
  ```

## 3. 独立 Sandbox 证书引导、恢复与轮换

独立于常驻 Worker Bridge 的 `paseo-*` 证书；仅在 CP 命名空间落 `sandbox-server-ca`（签发根）与 `sandbox-cp-client`（CP 客户端叶 + 公共 Client CA）。每台 Sandbox 的实例服务端 Secret（`sbx-<sandboxId>-tls`）由 CP 在建 Pod 前动态签发并仅注入实例叶/私钥与公共 `client-ca.crt`（`0440` + `fsGroup`）。

```bash
bash deploy/self-hosted/sandbox/bootstrap-sandbox-certs.sh \
  --cp-namespace agent-platform \
  /tmp/ap-sandbox-certs
kubectl apply -f /tmp/ap-sandbox-certs/sandbox-secrets.yaml
```

- **防覆盖**：输出目录已存在时脚本直接失败退出，不会覆盖旧 CA。
- **冷启恢复**：CP 重启后从上述两个 CP Secret 重载信任材料，经 K8s 核验原 Pod UID 与当前 IP 后接回在线沙箱。
- **轮换与排空**：轮换任一根 CA 前先停止 Sandbox 新建并排空现有 `ap-sandbox` 实例（确认 Pod 与 `sbx-*-tls` Secret 清零），再生成并替换 CP 命名空间两个 Secret，随后重启 CP。轮换 CP 客户端叶（同 `sandbox-client-ca` 签发）可直接更新 `sandbox-cp-client` 后重启 CP。

## 4. 真实 CNI 正反验证（严禁以“对端无监听”充当隔离证据）

在开放 A3 创建入口前，须在目标 CNI 集群执行正反实测：

1. **反向阻断（必须以真实可达目标验证超时/被拒，不能用无人监听的端口）**：
   - 在 `ap-sandbox` 内拉起受限测试 Pod，向**确认存活且正在监听**的集群目标发起连接（集群 `kube-dns:53`、`kubernetes.default.svc:443`、CP 命名空间 `control-plane:8080`、网关 `gateway:8080` / `gateway-admin-v2:8081`、以及公网已知 HTTPS 地址），全部必须被 Egress 默认拒绝阻断。
   - 从非 CP 命名空间或 CP 命名空间内**不带 `app.kubernetes.io/name=control-plane` 标签**的 Pod 访问测试沙箱 `:4701`（沙箱内须有真实监听进程），必须被 Ingress 策略阻断。
2. **正向放通与端到端联验（显式 opt-in）**：
   在具备 `control-plane` Pod 身份与网络可达性的位置执行完整启动 → mTLS/UID 就绪握手 → 新客户端重启接回 → 停止 → 按 UID 清理 Pod/Secret：
   ```bash
   AP_SANDBOX_A2_LIVE_SMOKE=1 \
   AP_SANDBOX_K8S_API_URL="https://kubernetes.default.svc" \
   AP_SANDBOX_K8S_TOKEN_FILE="/var/run/secrets/kubernetes.io/serviceaccount/token" \
   AP_SANDBOX_K8S_CA_FILE="/var/run/secrets/kubernetes.io/serviceaccount/ca.crt" \
   AP_SANDBOX_CP_NAMESPACE="agent-platform" \
   AP_SANDBOX_EXEC_NAMESPACE="ap-sandbox" \
   AP_SANDBOX_TEMPLATE_IMAGE="registry.example.internal/sandbox/template@sha256:<DIGEST>" \
   AP_SANDBOX_DAEMON_IMAGE="ghcr.io/lorelum/agent-platform/ap-sandbox-daemon@sha256:<DIGEST>" \
   go test -v ./internal/controlplane/adapters/kubernetes -run TestSandboxA2LiveSmoke -count=1
   ```
   验证结束后核对 `kubectl -n ap-sandbox get pods,secrets` 无残留试验资源，常驻工作区正常不受影响。

## 5. 回退顺序

1. 停止 Sandbox 新接入（禁用 A3 入口或停止试验调用）；
2. 清理 `ap-sandbox` 内所有由 CP 创建的 `sbx-*` Pod 与 `sbx-*-tls` Secret（核对无残留）；
3. 卸载专属执行域清单：`kubectl delete -k deploy/self-hosted/sandbox`；
4. 按需清理 CP 命名空间 `sandbox-server-ca` / `sandbox-cp-client` Secret；全程不触碰旧 Pi 执行域与常驻 Worker 资源。
