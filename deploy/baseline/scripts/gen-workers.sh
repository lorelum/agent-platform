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

# per-worker ConfigMap（#94 F2：Adopt 五类校验需要 <name>-config；内容 =
# baseline/config 真源 + desired-config.json 空 baseline——与 renderer 内置
# 默认对齐，adopt 后 reconcile 对拍 repaired=0）
indent4() { sed 's/^./    &/' "$1"; } # 仅缩进非空行，空行不留尾随空白
for name in "${names[@]}"; do
  {
    sed "s/__NAME__/${name}/g" "${TEMPLATE}"
    echo '---'
    echo '# per-worker ConfigMap（gen-workers 渲染；内容与 internal renderer 内置默认对齐）'
    echo 'apiVersion: v1'
    echo 'kind: ConfigMap'
    echo 'metadata:'
    echo "  name: ${name}-config"
    echo '  labels:'
    echo '    app.kubernetes.io/managed-by: agent-platform'
    echo "    agentplatform.io/container-id: ${name}"
    echo '    agentplatform.io/framework: codex'
    echo "    worker: ${name}"
    echo 'data:'
    echo '  config.toml: |'
    indent4 "${BASELINE}/config/codex-config.toml"
    echo '  model-catalog.json: |'
    indent4 "${BASELINE}/config/model-catalog.json"
    echo '  paseo-config.json: |'
    indent4 "${BASELINE}/config/paseo-config.json"
    echo '  desired-config.json: "{}"'
  } > "${OUT_DIR}/${name}.yaml"
  echo "  ✓ ${OUT_DIR}/${name}"
done

# YAML 解析自检（live #94 事故：模板缩进错误 regen 后未被发现，apply 才爆
# "mapping values are not allowed"）。python3/pyyaml 可用即校验，缺失则提醒不阻塞。
if command -v python3 >/dev/null 2>&1 && python3 -c 'import yaml' 2>/dev/null; then
  for name in "${names[@]}"; do
    python3 -c "
import yaml
list(yaml.safe_load_all(open('${OUT_DIR}/${name}.yaml', encoding='utf-8')))
print('  ✓ ${name}.yaml YAML 解析通过')
"
  done
else
  echo '  ⚠ python3/pyyaml 不可用，跳过 YAML 自检（建议 pip3 install pyyaml）'
fi

# 缩量提醒：目录里多于本次 N 的旧生成物不会被本脚本删除
ls "${OUT_DIR}"/codex-worker-*.yaml 2>/dev/null | while read -r f; do
  base="$(basename "${f}" .yaml)"
  case " ${names[*]} " in
    *" ${base} "*) ;;
    *) echo "  ⚠ 存在旧生成物未被本次覆盖: ${base}.yaml（缩量请手动 git rm）" ;;
  esac
done

echo "完成。请提交生成物: git add deploy/baseline/manifests/"
