#!/usr/bin/env bash
# ============================================================
# apply.sh —— 部署基线到 namespace agents
# 用法:
#   ./apply.sh all      ns + config + secrets + 中继 + 全部 worker
#   ./apply.sh infra    ns + config + secrets + happy-server + cloudflared
#   ./apply.sh workers  全部已生成的 codex-worker-*.yaml
#   ./apply.sh status   概览
# 前置: kubectl 上下文正确；sops 可用且 age 私钥在
#       ~/.config/sops/age/keys.txt（解密 secrets.enc.yaml）
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
BASELINE="$(cd "${SELF}/.." && pwd)"
MANIFESTS="${BASELINE}/manifests"
NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
SOPS="${SOPS:-sops}"
TARGET="${1:-all}"

apply_namespace() {
  "${KUBECTL}" apply -f "${MANIFESTS}/namespace.yaml"
}

apply_config() {
  # ConfigMap 从源文件生成（单一事实源 = config/codex-config.toml）
  "${KUBECTL}" -n "${NS}" create configmap codex-config \
    --from-file=config.toml="${BASELINE}/config/codex-config.toml" \
    --dry-run=client -o yaml | "${KUBECTL}" apply -f -
}

apply_secrets() {
  "${SOPS}" -d "${MANIFESTS}/secrets.enc.yaml" | "${KUBECTL}" -n "${NS}" apply -f -
}

apply_relay() {
  "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/happy-server.yaml" \
    -f "${MANIFESTS}/cloudflared.yaml"
  "${KUBECTL}" -n "${NS}" rollout status deployment/happy-server --timeout=600s
  "${KUBECTL}" -n "${NS}" rollout status deployment/cloudflared --timeout=600s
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
  for d in $(${KUBECTL} -n "${NS}" get deploy -l app=codex-worker -o name); do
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
    echo ">> 部署中继（ns/config/secrets/happy-server/cloudflared）..."
    apply_namespace; apply_config; apply_secrets; apply_relay
    ;;
  workers)
    echo ">> 部署全部 worker..."
    apply_workers
    ;;
  all)
    echo ">> 部署基线全套..."
    apply_namespace; apply_config; apply_secrets; apply_relay; apply_workers
    ;;
  status)
    show_status
    ;;
  *)
    echo "用法: $0 {all|infra|workers|status}"
    exit 1
    ;;
esac

echo ">> 完成。"
echo ">> 提示: 本次若合入了镜像层变更（Dockerfile/supervisord.conf），manifest"
echo "        内容不变、apply 不会触发滚动，需手动执行："
echo "        kubectl -n ${NS} rollout restart deploy/<name>"
