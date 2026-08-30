#!/usr/bin/env bash
# ============================================================
# rollback.sh —— 双档回滚（AP-08 Q2）
#   快档: ./rollback.sh undo [deployment ...]
#         rollout undo 回退上一 ReplicaSet（默认 = 基线全部 deployment）
#   慢档: ./rollback.sh tag <git-tag>
#         git checkout 旧 tag → ./apply.sh all → 切回原分支
#         （旧 tag 的 manifests 引用旧镜像 tag，镜像与清单同步回退）
# PVC 永不回滚：本脚本不含任何 PVC/删除操作；数据问题走备份恢复流程
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
MODE="${1:-}"

all_deployments() {
  "${KUBECTL}" -n "${NS}" get deploy -o jsonpath='{.items[*].metadata.name}'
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
    BRANCH="$(git -C "${SELF}/../.." rev-parse --abbrev-ref HEAD)"
    git -C "${SELF}/../.." fetch --tags --quiet
    git -C "${SELF}/../.." checkout --quiet "${TAG}"
    "${SELF}/apply.sh" all
    git -C "${SELF}/../.." checkout --quiet "${BRANCH}"
    echo ">> 已按 ${TAG} 重apply；工作分支已切回 ${BRANCH}"
    ;;
  *)
    echo "用法: $0 {undo [deployment ...] | tag <git-tag>}"
    echo "PVC 永不回滚（本脚本不碰 PVC）"
    exit 1
    ;;
esac

echo ">> 完成。"
