#!/usr/bin/env bash
# ============================================================
# rollback.sh —— 双档回滚（AP-08 Q2）
#   快档: ./rollback.sh undo [deployment ...]
#         rollout undo 回退上一 ReplicaSet（默认 = 基线全部 deployment）
#   慢档: ./rollback.sh tag <git-tag>
#         git checkout 旧 tag → 按 manifests 重apply（secrets-exclude）→ 切回原分支
#         （旧 tag 的 manifests 引用旧镜像 tag，镜像与清单同步回退）
# secrets-exclude（密钥出库 #22）：慢档不跑旧 tag 的 apply.sh——它会 sops 解密
#   旧密文并覆盖 live Secret（旧 key 可能已轮换作废，覆盖 = 链路静默断）。
#   live Secret 是密钥唯一真源，回滚永不触碰；若回滚后缺密钥，用
#   bootstrap-secrets.sh 或 kubectl patch 恢复（见 README）。
# PVC 永不回滚：本脚本不含任何 PVC/删除操作；数据问题走备份恢复流程
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
BASELINE="$(cd "${SELF}/.." && pwd)"
MANIFESTS="${BASELINE}/manifests"
NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
MODE="${1:-}"

all_deployments() {
  "${KUBECTL}" -n "${NS}" get deploy -o jsonpath='{.items[*].metadata.name}'
}

# split_gateway_manifest：与 apply.sh 同款（自包含，见彼处注释）——
# 稳定数据面 Service（kind: Service 且 name: gateway）单独拆出。
split_gateway_manifest() {
  awk -v base="$2" -v sw="$3" '
    function flush() {
      if (buf == "") return
      if (buf ~ /(^|\n)kind:[[:space:]]*Service/ && buf ~ /(^|\n)[[:space:]]*name:[[:space:]]*gateway\r?(\n|$)/) {
        printf "%s---\n", buf >> sw
      } else if (buf ~ /(^|\n)kind:/) {
        printf "%s---\n", buf >> base
      }
      buf = ""
    }
    /^---[[:space:]]*$/ { flush(); next }
    { buf = buf $0 "\n" }
    END { flush() }
  ' "$1"
}

# 在已 checkout 的旧 tag 树内执行：ns → config → 网关(若有) → 中继 → workers，
# 显式跳过一切 Secret 文件（secrets.enc.yaml / secrets.yaml / *.example）
apply_without_secrets() {
  "${KUBECTL}" apply -f "${MANIFESTS}/namespace.yaml"
  "${KUBECTL}" -n "${NS}" create configmap codex-config \
    --from-file=config.toml="${BASELINE}/config/codex-config.toml" \
    --dry-run=client -o yaml | "${KUBECTL}" apply -f -

  local f deploy rendered base sw node_ip ip i
  # 网关：兼容新旧 tag 形态（v2 接管前 = llm-gateway.yaml/nginx；之后 =
  # llm-gateway-v2.yaml）。回滚同切换纪律（PR #70 review F1）：工作负载先
  # Ready，再切稳定 Service selector，最后确认 endpoint 恢复。
  # 回滚到旧 tag 时 v2 对象残留无害（旁路不接流量，可手动 delete 清理）
  for f in llm-gateway llm-gateway-v2; do
    [ -f "${MANIFESTS}/${f}.yaml" ] || continue
    deploy="${f}"
    rendered="$(mktemp)"; base="$(mktemp)"; sw="$(mktemp)"
    if grep -q '__NODE_IP__' "${MANIFESTS}/${f}.yaml"; then
      node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
      sed "s/__NODE_IP__/${node_ip}/g" "${MANIFESTS}/${f}.yaml" > "${rendered}"
    else
      cp "${MANIFESTS}/${f}.yaml" "${rendered}"
    fi
    split_gateway_manifest "${rendered}" "${base}" "${sw}"
    "${KUBECTL}" -n "${NS}" apply -f "${base}"
    "${KUBECTL}" -n "${NS}" rollout status "deployment/${deploy}" --timeout=300s
    "${KUBECTL}" -n "${NS}" apply -f "${sw}"
    for i in 1 2 3 4 5; do
      ip="$("${KUBECTL}" -n "${NS}" get endpoints gateway \
        -o jsonpath='{.subsets[*].addresses[*].ip}' 2>/dev/null || true)"
      [ -n "${ip}" ] && break
      sleep 2
    done
    rm -f "${rendered}" "${base}" "${sw}"
  done

  # happy-server 已退役（#56，manifest 删除）；隧道客户端保留
  for f in cloudflared; do
    [ -f "${MANIFESTS}/${f}.yaml" ] && "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/${f}.yaml"
  done
  # shellcheck disable=SC2044
  for f in $(ls "${MANIFESTS}"/codex-worker-*.yaml 2>/dev/null); do
    "${KUBECTL}" -n "${NS}" apply -f "${f}"
  done

  for d in $(all_deployments); do
    "${KUBECTL}" -n "${NS}" rollout status "deployment/${d}" --timeout=900s
  done
}

case "${MODE}" in
  undo)
    shift || true
    targets=("$@")
    [ "${#targets[@]}" -eq 0 ] && read -ra targets <<< "$(all_deployments)"
    for d in "${targets[@]}"; do
      echo ">> rollout undo deployment/${d}"
      "${KUBECTL}" -n "${NS}" rollout undo "deployment/${d}"
      "${KUBECTL}" -n "${NS}" rollout status "deployment/${d}" --timeout=300s
    done
    ;;
  tag)
    TAG="${2:?用法: $0 tag <git-tag>}"
    BRANCH="$(git -C "${BASELINE}/../.." rev-parse --abbrev-ref HEAD)"
    git -C "${BASELINE}/../.." fetch --tags --quiet
    git -C "${BASELINE}/../.." checkout --quiet "${TAG}"
    apply_without_secrets
    git -C "${BASELINE}/../.." checkout --quiet "${BRANCH}"
    echo ">> 已按 ${TAG} 重apply（secrets-exclude：未触碰 live Secret）"
    echo ">> 注意：回滚到出库前的 tag（≤v1.1）后，若需要密钥操作，"
    echo ">>       用 bootstrap-secrets.sh / kubectl patch（旧密文 key 可能已作废）"
    ;;
  *)
    echo "用法: $0 {undo [deployment ...] | tag <git-tag>}"
    echo "PVC 永不回滚（本脚本不碰 PVC）；Secret 永不回滚（live 为唯一真源）"
    exit 1
    ;;
esac

echo ">> 完成。"
