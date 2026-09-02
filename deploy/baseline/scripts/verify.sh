#!/usr/bin/env bash
# ============================================================
# verify.sh —— 基线一键冒烟（AP-08 B6）
# 检查:
#   ① Pod 全部 Running/Ready
#   ② 每个 worker 双实例 supervisord program 全 RUNNING（B1 拓扑）
#   ③ ws 4500：worker 自监听 + Service DNS 从 happy-server 可达
#   ④ PVC 全部 Bound
#   ⑤ 人工项提示（手机配对 / 会话收发）
# 退出码: 0=全绿；1=存在硬失败
# ============================================================
set -euo pipefail

NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
fail=0

ok()   { printf '  [PASS] %s\n' "$*"; }
bad()  { printf '  [FAIL] %s\n' "$*"; fail=1; }

echo "== ① Pod 状态 =="
# 列序：NAME READY STATUS ...；READY 为 ready/desired，须相等
unready="$("${KUBECTL}" -n "${NS}" get pods --no-headers 2>/dev/null | awk '{split($2,r,"/"); if ($3!="Running" || r[1]!=r[2]) print $1}')"
if [ -z "${unready}" ] && [ -n "$("${KUBECTL}" -n "${NS}" get pods --no-headers 2>/dev/null)" ]; then
  ok "全部 pod Running/Ready"
else
  bad "未就绪 pod: $(echo "${unready}" | tr '\n' ' ')"
fi
"${KUBECTL}" -n "${NS}" get pods -o wide

echo "== ② worker 双实例拓扑 =="
for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o jsonpath='{.items[*].metadata.name}'); do
  status="$("${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
    supervisorctl -c /etc/supervisor/supervisord.conf status 2>/dev/null || true)"
  if echo "${status}" | grep -q '^happy-codex.*RUNNING' \
     && echo "${status}" | grep -q '^codex-app-server.*RUNNING'; then
    ok "${d}: happy-codex + codex-app-server 均 RUNNING"
  else
    bad "${d}: 拓扑异常
${status}"
  fi
done

echo "== ③ ws 4500 连通 =="
first_worker=""
for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o jsonpath='{.items[*].metadata.name}'); do
  [ -z "${first_worker}" ] && first_worker="${d}"
  if "${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- node -e \
    "require('net').connect(4500,'127.0.0.1').on('connect',()=>process.exit(0)).on('error',()=>process.exit(1))" \
    2>/dev/null; then
    ok "${d}: 4500 自监听"
  else
    bad "${d}: 4500 未监听（codex-app-server 异常）"
  fi
done
if [ -n "${first_worker}" ]; then
  if "${KUBECTL}" -n "${NS}" exec deploy/happy-server -- node -e \
    "require('net').connect(4500,'${first_worker}').on('connect',()=>process.exit(0)).on('error',()=>process.exit(1))" \
    2>/dev/null; then
    ok "Service DNS: happy-server → ${first_worker}:4500 可达"
  else
    bad "Service DNS: happy-server → ${first_worker}:4500 不可达"
  fi
fi

echo "== ④ PVC =="
unbound="$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null | awk '$2!="Bound" {print $1}')"
if [ -z "${unbound}" ] && [ -n "$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null)" ]; then
  ok "全部 PVC Bound"
else
  bad "未 Bound PVC: $(echo "${unbound}" | tr '\n' ' ')"
fi
"${KUBECTL}" -n "${NS}" get pvc

echo "== ⑤ 人工项（无法脚本化）=="
echo "  - 手机 Happy App 扫码完成配对（fresh namespace 首次）"
echo "  - 发一条消息并收到回复（链路: Tunnel → happy-server → worker → 中转站 → 模型）"
echo "  - 滚动数据保留: kubectl -n ${NS} rollout restart 后会话仍可见"

if [ "${fail}" -eq 0 ]; then
  echo "== 冒烟结果: 全绿 =="
else
  echo "== 冒烟结果: 存在失败项 =="
fi
exit "${fail}"
