#!/usr/bin/env bash
# ============================================================
# verify.sh —— 基线一键冒烟（AP-08 B6；happy 退役 #56 后更新）
# 检查:
#   ① Pod 全部 Running/Ready
#   ② 每个 worker 双实例 supervisord program 全 RUNNING（codex-app-server + paseo-daemon）
#   ③ ws 4500：worker 自监听 + Service DNS 从 cloudflared 可达
#   ④ PVC 全部 Bound
#   ⑤ G1（#22 PR③）+ Go 网关 v2 断言（ADR 0003；v2 已接管稳定名 gateway:8080）：
#      /healthz、admin 无凭据 401、worker→gateway 全代理路径、白名单 404、
#      RBAC 最小权限、env/config 零密钥判据（排除清单：codex-ws-token）
#   ⑥ 人工项提示（手机配对 / 会话收发）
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
  if echo "${status}" | grep -q '^codex-app-server.*RUNNING' \
     && echo "${status}" | grep -q '^paseo-daemon.*RUNNING'; then
    ok "${d}: codex-app-server + paseo-daemon 均 RUNNING"
  else
    bad "${d}: 拓扑异常
${status}"
  fi
done

echo "== ③ ws 4500 连通 =="
for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o jsonpath='{.items[*].metadata.name}'); do
  if "${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- node -e \
    "require('net').connect(4500,'127.0.0.1').on('connect',()=>process.exit(0)).on('error',()=>process.exit(1))" \
    2>/dev/null; then
    ok "${d}: 4500 自监听"
  else
    bad "${d}: 4500 未监听（codex-app-server 异常）"
  fi
done

echo "== ④ PVC =="
unbound="$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null | awk '$2!="Bound" {print $1}')"
if [ -z "${unbound}" ] && [ -n "$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null)" ]; then
  ok "全部 PVC Bound"
else
  bad "未 Bound PVC: $(echo "${unbound}" | tr '\n' ' ')"
fi
"${KUBECTL}" -n "${NS}" get pvc

echo "== ⑤ G1：网关连通 + 密钥不可见（#22 PR③；Go 网关 v2 接管 gateway:8080）=="
# 网关自检：v2 进程级 /healthz（distroless 无 shell——经 apiserver service
# proxy，源 = 节点 IP，ingress NP 已放行；管理监听，无 Bearer）
if "${KUBECTL}" -n "${NS}" get --raw \
    "/api/v1/namespaces/${NS}/services/gateway-admin-v2:8081/proxy/healthz" >/dev/null 2>&1; then
  ok "gateway /healthz 200（进程级就绪）"
else
  bad "gateway /healthz 不可达"
fi
# 管理面鉴权：无 token 的 /admin/config 必须 401。后端 401 经 apiserver
# proxy 被翻译成 kubectl 报错文本（无字面 401）："You must be logged in to
# the server (the server has asked for the client to provide credentials)"
# （2026-09-09 live 校准：原 grep '401' 落空造成假 FAIL）
admin_resp="$("${KUBECTL}" -n "${NS}" get --raw \
  "/api/v1/namespaces/${NS}/services/gateway-admin-v2:8081/proxy/admin/config" 2>&1 || true)"
if echo "${admin_resp}" | grep -qiE '401|unauthorized|credentials'; then
  ok "gateway /admin/config 无凭据 → 401"
else
  bad "gateway /admin/config 无凭据未拒绝（鉴权失效？）: ${admin_resp}"
fi
for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o jsonpath='{.items[*].metadata.name}'); do
  # 全代理路径（Bearer 注入 + egress NP + 上游认证一并覆盖）
  code="$("${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
    curl -s -m 10 -o /dev/null -w '%{http_code}' http://gateway:8080/v1/models 2>/dev/null || echo 000)"
  case "${code}" in
    2*|3*|401|403|404) ok "${d}: gateway /v1/models → ${code}（网关可达）" ;;
    *) bad "${d}: gateway /v1/models → ${code}（5xx/超时 = 代理路径断）" ;;
  esac
  # 白名单语义：数据面无 /health（旧 nginx 端点已退役），应 404 而非 200
  whcode="$("${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
    curl -s -m 10 -o /dev/null -w '%{http_code}' http://gateway:8080/health 2>/dev/null || echo 000)"
  if [ "${whcode}" = "404" ]; then
    ok "${d}: gateway /health → 404（白名单 fail-closed）"
  else
    bad "${d}: gateway /health → ${whcode}（期望 404）"
  fi
  # env 零密钥（G1 硬判据；排除清单：codex-ws-token=集群 capability，非上游密钥）
  if "${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
      sh -c 'env | grep -qE "^(OPENAI_API_KEY|.*API_KEY.*)="' 2>/dev/null; then
    bad "${d}: env 中存在 API_KEY 类变量（G1 违规）"
  else
    ok "${d}: env 无 API_KEY 类变量"
  fi
  # config 零密钥（env_key / sk- 模式；排除注释行——首跑实测：注释里"无 env_key"
  # 字样被 grep 命中产生误报 FAIL）
  cfg_hit="$("${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
    grep -hE 'env_key|sk-[A-Za-z0-9_-]{20,}' /etc/codex-config/config.toml 2>/dev/null \
    | grep -v '^[[:space:]]*#' || true)"
  if [ -z "${cfg_hit}" ]; then
    ok "${d}: config.toml 无 env_key / apikey 模式"
  else
    bad "${d}: config.toml 疑似含密钥材料: ${cfg_hit}"
  fi
done
# 文件系统抽查（软判据：会话历史可能合法含敏感样例，命中仅列出供人工判定，不计失败）
echo "  [INFO] 文件系统 sk- 模式抽查（人工确认级，不计硬失败）："
for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o jsonpath='{.items[*].metadata.name}'); do
  hits="$("${KUBECTL}" -n "${NS}" exec "deploy/${d}" -- \
    grep -rlE 'sk-[A-Za-z0-9_-]{20,}' /root/.codex /workspace 2>/dev/null | head -5 || true)"
  if [ -n "${hits}" ]; then
    echo "  [CONFIRM?] ${d}: ${hits}"
  else
    ok "${d}: /root/.codex /workspace 无 sk- 模式文件"
  fi
done

# RBAC 最小权限（人工核对：get/watch/patch 单对象，无 list/update/create/delete）
verbs="$("${KUBECTL}" -n "${NS}" get role llm-gateway-v2-secret \
  -o jsonpath='{.rules[0].verbs[*]}' 2>/dev/null || true)"
if [ "${verbs}" = "get watch patch" ]; then
  ok "RBAC verbs = get watch patch（无 list/update/create/delete）"
else
  bad "RBAC verbs 异常: ${verbs:-未读取到}"
fi

echo "== ⑥ 人工项（无法脚本化）=="
echo "  - 手机 Paseo app 配对（fresh namespace 首次）：paseo-1.lorelum.com + 密码"
echo "  - 发一条消息并收到回复（链路: Tunnel → paseo daemon → worker → 中转站 → 模型）"
echo "  - 滚动数据保留: kubectl -n ${NS} rollout restart 后会话仍可见"

if [ "${fail}" -eq 0 ]; then
  echo "== 冒烟结果: 全绿 =="
else
  echo "== 冒烟结果: 存在失败项 =="
fi
exit "${fail}"

# —— #92 密钥不可见断言：worker env/日志不含控制面/Gateway/上游密钥，IPC token 无明文 ——
echo "== worker 密钥不可见断言 =="
for w in $(kubectl get deploy -l app=codex-worker -o name 2>/dev/null | cut -d/ -f2); do
  env_dump=$(kubectl exec "deploy/$w" -- env 2>/dev/null || true)
  for banned in CONTROL_PLANE_TOKEN GATEWAY_ADMIN_TOKEN; do
    if echo "$env_dump" | grep -q "^$banned="; then
      echo "✗ $w env 含 $banned（红线）"; FAILED=1
    fi
  done
  # IPC token 值不得出现在 env/日志（键名 IPC_TOKEN_FILE 是路径，合法）
  ipc_val=$(kubectl get secret "$w-ipc" -o jsonpath='{.data.token}' 2>/dev/null | base64 -d || true)
  if [ -n "$ipc_val" ] && { echo "$env_dump" | grep -qF -- "$ipc_val" || kubectl logs "deploy/$w" --tail=500 2>/dev/null | grep -qF -- "$ipc_val"; }; then
    echo "✗ $w 泄漏 IPC token 明文（红线）"; FAILED=1
  fi
  echo "  ✓ $w 密钥面检查完成"
done
