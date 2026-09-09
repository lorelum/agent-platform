#!/usr/bin/env bash
# ============================================================
# apply.sh —— 部署基线到 namespace agents
# 用法:
#   ./apply.sh all      ns + config + secrets 校验 + 网关 + 中继 + 全部 worker
#   ./apply.sh infra    ns + config + secrets 校验 + 网关 + cloudflared
#   ./apply.sh gateway-v2  Go 网关 v2 并行验证对象（ADR 0003；不进 all——验证期手动）
#   ./apply.sh workers  全部已生成的 codex-worker-*.yaml
#   ./apply.sh status   概览
# 前置: kubectl 上下文正确；密钥由 bootstrap-secrets.sh 在集群侧创建
#       （密钥出库 #22：apply 不再触碰 Secret，只做存在性校验）
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
BASELINE="$(cd "${SELF}/.." && pwd)"
MANIFESTS="${BASELINE}/manifests"
NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
TARGET="${1:-all}"

apply_namespace() {
  "${KUBECTL}" apply -f "${MANIFESTS}/namespace.yaml"
}

apply_config() {
  # ConfigMap 从源文件生成（单一事实源 = config/ 目录）
  #   config.toml      → codex 配置（/etc/codex-config/config.toml，热读）
  #   model-catalog.json → codex 模型目录（context_window/思考档位；model_catalog_json 指向）
  #   paseo-config.json → paseo daemon 配置模板（worker 首启写入 /root/.paseo/config.json）
  "${KUBECTL}" -n "${NS}" create configmap codex-config \
    --from-file=config.toml="${BASELINE}/config/codex-config.toml" \
    --from-file=model-catalog.json="${BASELINE}/config/model-catalog.json" \
    --from-file=paseo-config.json="${BASELINE}/config/paseo-config.json" \
    --dry-run=client -o yaml | "${KUBECTL}" apply -f -
}

check_secrets() {
  # 逐对象逐键校验（缺则报错并指向 bootstrap；不写任何值）
  "${SELF}/bootstrap-secrets.sh"
}

apply_gateway() {
  # llm-gateway.yaml 的 NetworkPolicy 含 __NODE_IP__ 占位符，apply 前渲染
  local rendered node_ip
  node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
  if [ -z "${node_ip}" ]; then
    echo "无法解析节点 InternalIP（llm-gateway 的 NetworkPolicy 渲染需要它）" >&2
    exit 1
  fi
  rendered="$(mktemp)"
  trap 'rm -f "${rendered}"' RETURN
  sed "s/__NODE_IP__/${node_ip}/g" "${MANIFESTS}/llm-gateway.yaml" > "${rendered}"
  "${KUBECTL}" -n "${NS}" apply -f "${rendered}"
  "${KUBECTL}" -n "${NS}" rollout status deployment/llm-gateway --timeout=300s
}

apply_relay() {
  # happy 已退役（#56）；隧道客户端仍部署（paseo 手机通道 + 未来平台入口）
  "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/cloudflared.yaml"
  "${KUBECTL}" -n "${NS}" rollout status deployment/cloudflared --timeout=600s
}

apply_gateway_v2() {
  # llm-gateway-v2.yaml 的 NetworkPolicy 同样含 __NODE_IP__ 占位符
  # （ingress: kubelet 探针；egress: 上游:3000 + kube-apiserver:6443）。
  # 验证期独立目标，不并入 all/infra——v2 验收通过后由切换 PR 接管稳定名。
  local rendered node_ip
  node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
  if [ -z "${node_ip}" ]; then
    echo "无法解析节点 InternalIP（llm-gateway-v2 的 NetworkPolicy 渲染需要它）" >&2
    exit 1
  fi
  rendered="$(mktemp)"
  trap 'rm -f "${rendered}"' RETURN
  sed "s/__NODE_IP__/${node_ip}/g" "${MANIFESTS}/llm-gateway-v2.yaml" > "${rendered}"
  "${KUBECTL}" -n "${NS}" apply -f "${rendered}"
  "${KUBECTL}" -n "${NS}" rollout status deployment/llm-gateway-v2 --timeout=300s
}

worker_manifests() {
  # codex-worker-*.yaml（template 是点号命名，不会被此 glob 命中）
  ls "${MANIFESTS}"/codex-worker-*.yaml 2>/dev/null || true
}

apply_workers() {
  local files
  files="$(worker_manifests)"
  [ -n "${files}" ] || { echo "没有已生成的 worker manifest（先跑 gen-workers.sh）"; exit 1; }
  # kubectl apply 不接受 -f a.yaml b.yaml 形式的多文件（第二个起成裸位置参数被拒）；
  # 逐文件 apply（B5 首次两实例时实测暴露）
  # shellcheck disable=SC2086
  for f in ${files}; do
    "${KUBECTL}" -n "${NS}" apply -f "${f}"
  done
  # 冷拉一次 worker 镜像实测 ~5min（:main 可变 tag + Always → 每 digest 全量），
  # 窗口须覆盖；PR #7 收敛时 300s 曾假阴性超时（实际滚动成功）
  for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o name); do
    "${KUBECTL}" -n "${NS}" rollout status "${d}" --timeout=900s
  done
}

show_status() {
  echo ">> pods:";      "${KUBECTL}" -n "${NS}" get pods -o wide
  echo ">> services:";  "${KUBECTL}" -n "${NS}" get svc
  echo ">> PVCs:";      "${KUBECTL}" -n "${NS}" get pvc
}

case "${TARGET}" in
  infra)
    echo ">> 部署基础设施（ns/config/secrets 校验/网关/中继）..."
    apply_namespace; apply_config; check_secrets; apply_gateway; apply_relay
    ;;
  gateway-v2)
    echo ">> 部署 llm-gateway-v2（并行验证对象，ADR 0003 / Issue #66）..."
    apply_namespace; check_secrets; apply_gateway_v2
    ;;
  workers)
    echo ">> 部署全部 worker..."
    # worker 依赖 codex-config ConfigMap（provider 块 = 进程启动读）；
    # PR② 落地实测：跳过 config 的 workers 目标会滚出读旧配置的 pod
    # （Missing OPENAI_API_KEY）。幂等前置，零成本。
    apply_config
    apply_workers
    ;;
  all)
    echo ">> 部署基线全套..."
    apply_namespace; apply_config; check_secrets; apply_gateway; apply_relay; apply_workers
    ;;
  status)
    show_status
    ;;
  *)
    echo "用法: $0 {all|infra|gateway-v2|workers|status}"
    exit 1
    ;;
esac

echo ">> 完成。"
echo ">> 提示: 本次若合入了镜像层变更（Dockerfile/supervisord.conf/nginx 模板），manifest"
echo "        内容不变、apply 不会触发滚动，需手动执行："
echo "        kubectl -n ${NS} rollout restart deploy/<name>"
