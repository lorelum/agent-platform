#!/usr/bin/env bash
# ============================================================
# gen-workers.sh —— 从 template 渲染 N 个 worker manifest
# 产物提交仓库（可审查、可 diff、apply 零生成依赖）
# 用法:
#   ./gen-workers.sh N                    # 名字缺省 codex-worker-1..N
#   ./gen-workers.sh N alice bob ...      # 自定义名字（数量须等于 N）
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
BASELINE="$(cd "${SELF}/.." && pwd)"
TEMPLATE="${BASELINE}/manifests/codex-worker.template.yaml"
OUT_DIR="${BASELINE}/manifests"

N="${1:?用法: $0 N [names...]}"
shift || true

names=()
if [ "$#" -gt 0 ]; then
  names=("$@")
else
  for i in $(seq 1 "${N}"); do names+=("codex-worker-${i}"); done
fi
[ "${#names[@]}" -eq "${N}" ] || { echo "名字数量(${#names[@]}) != N(${N})"; exit 1; }

for name in "${names[@]}"; do
  sed "s/__NAME__/${name}/g" "${TEMPLATE}" > "${OUT_DIR}/${name}.yaml"
  echo "  ✓ ${OUT_DIR}/${name}"
done

# 缩量提醒：目录里多于本次 N 的旧生成物不会被本脚本删除
ls "${OUT_DIR}"/codex-worker-*.yaml 2>/dev/null | while read -r f; do
  base="$(basename "${f}" .yaml)"
  case " ${names[*]} " in
    *" ${base} "*) ;;
    *) echo "  ⚠ 存在旧生成物未被本次覆盖: ${base}.yaml（缩量请手动 git rm）" ;;
  esac
done

echo "完成。请提交生成物: git add deploy/baseline/manifests/"
