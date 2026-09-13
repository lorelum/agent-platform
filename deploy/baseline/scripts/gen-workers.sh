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
indent4() { awk '{ print "    " $0 }' "$1"; } # awk 每行补换行：源文件缺尾换行时 sed 会与后续 echo 拼行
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

# YAML 解析 + 结构自检（live 三连事故的对策固化）：
#   #95 模板缩进错误 → 解析校验；#96 volumeMounts 残留 → mounts⊆volumes；
#   #97 源文件缺尾换行致嵌入拼行 → CM data 键集 + JSON 值可解析。
# python3/pyyaml 可用即校验，缺失则提醒不阻塞。
if command -v python3 >/dev/null 2>&1 && python3 -c 'import yaml' 2>/dev/null; then
  for name in "${names[@]}"; do
    python3 - "${OUT_DIR}/${name}.yaml" "${name}" <<'PY'
import json, sys, yaml
path, name = sys.argv[1], sys.argv[2]
docs = [d for d in yaml.safe_load_all(open(path, encoding='utf-8')) if d]
kinds = {(d['kind'], d['metadata']['name']) for d in docs}
expect = {('Deployment', name), ('Service', name), ('ConfigMap', f'{name}-config')}
expect |= {('PersistentVolumeClaim', f'{name}-{s}') for s in ('workspace', 'codex', 'paseo')}
assert expect <= kinds, f'缺对象: {expect - kinds}'
dep = next(d for d in docs if d['kind'] == 'Deployment')
assert dep['spec']['strategy']['type'] == 'Recreate', 'strategy 非 Recreate'
spec = dep['spec']['template']['spec']
vols = {v['name'] for v in spec['volumes']}
mounts = {m['name'] for c in spec['containers'] for m in c.get('volumeMounts', [])}
assert mounts <= vols, f'volumeMounts 无对应卷: {mounts - vols}'
assert dep['spec']['template']['metadata']['labels']['agentplatform.io/container-id'] == name
# 全对象平台四键（Adopt 归属校验集 = renderer platformLabels，四连事故对策）
plat = {
    'app.kubernetes.io/managed-by': 'agent-platform',
    'agentplatform.io/container-id': name,
    'agentplatform.io/framework': 'codex',
    'worker': name,
}
label_targets = [dep['metadata']['labels'], dep['spec']['template']['metadata']['labels']]
label_targets += [d['metadata']['labels'] for d in docs
                  if d['kind'] in ('Service', 'ConfigMap', 'PersistentVolumeClaim')]
for labels in label_targets:
    for key, want in plat.items():
        assert labels.get(key) == want, f'标签 {key}={labels.get(key)!r} 期望 {want!r}'
cm = next(d for d in docs if d['kind'] == 'ConfigMap')
data = cm['data']
assert set(data) == {'config.toml', 'model-catalog.json', 'paseo-config.json', 'desired-config.json'}, f'CM data 键异常: {sorted(data)}'
for key in ('model-catalog.json', 'paseo-config.json', 'desired-config.json'):
    json.loads(data[key])
assert data['config.toml'].endswith('\n') and 'paseo-config.json:' not in data['model-catalog.json']
print(f'  ✓ {name}.yaml 解析+结构+CM 内容自检通过')
PY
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
