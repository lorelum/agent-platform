#!/usr/bin/env bash
# ============================================================
# verify.sh —— 基线基础设施冒烟（AP-08 B6；worker 供给面已退役 #110）
# 检查:
#   ① Pod 全部 Running/Ready
#   ② PVC 全部 Bound
#   ③ G1（#22 PR③）+ Go 网关 v2 断言（ADR 0003；v2 已接管稳定名 gateway:8080）：
#      /healthz、admin 无凭据 401、RBAC 最小权限
#   ④ 人工项提示（手机配对 / 会话收发）
# worker 已不在基线管辖（控制面供给/纳管，#110）——本脚本只验证基础设施。
# ⚠️ 职责边界（防误判"全系统已验收"）：原 worker 检查已移除并归平台侧 live
#   验收（#122 口径）——worker→gateway 连通 / 白名单 404 / env 与 config 零密钥 /
#   IPC token 不泄漏 / 会话链路，均由 control-plane 侧验证承担；
#   verify.sh 全绿 = 基础设施绿，≠ 整系统绿。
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

echo "== ② PVC =="
unbound="$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null | awk '$2!="Bound" {print $1}')"
if [ -z "${unbound}" ] && [ -n "$("${KUBECTL}" -n "${NS}" get pvc --no-headers 2>/dev/null)" ]; then
  ok "全部 PVC Bound"
else
  bad "未 Bound PVC: $(echo "${unbound}" | tr '\n' ' ')"
fi
"${KUBECTL}" -n "${NS}" get pvc

echo "== ③ G1：网关连通 + 鉴权（#22 PR③；Go 网关 v2 接管 gateway:8080）=="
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

# RBAC 最小权限（人工核对：get/watch/patch 单对象，无 list/update/create/delete）
verbs="$("${KUBECTL}" -n "${NS}" get role llm-gateway-v2-secret \
  -o jsonpath='{.rules[0].verbs[*]}' 2>/dev/null || true)"
if [ "${verbs}" = "get watch patch" ]; then
  ok "RBAC verbs = get watch patch（无 list/update/create/delete）"
else
  bad "RBAC verbs 异常: ${verbs:-未读取到}"
fi

# paseo 接线：worker-router Service 必须有 endpoint——缺失 = IngressRoute 无后端，
# 手机 ws 直接 1006（迁移窗口实测缺口，症状离原因两级远）
wr_ep="$("${KUBECTL}" -n "${NS}" get endpoints worker-router \
  -o jsonpath='{.subsets[0].addresses[0].ip}' 2>/dev/null || true)"
if [ -n "${wr_ep}" ]; then
  ok "worker-router endpoints 非空（IngressRoute → CP vhost 接线在位）"
else
  bad "worker-router 无 endpoints（手机将 1006——该对象已归 infra-gitops Flux 管理，检查其 kustomization 状态）"
fi

echo "== ④ 人工项（无法脚本化）=="
echo "  - 手机 Paseo app 配对（fresh namespace 首次）：ctr-<hex12>.agent.internal.lorelum.com + 密码"
echo "  - 发一条消息并收到回复（链路: 私有 Traefik websecureinternal → control-plane vhost → paseo daemon → worker → 网关 → 模型）"

if [ "${fail}" -eq 0 ]; then
  echo "== 冒烟结果: 全绿 =="
else
  echo "== 冒烟结果: 存在失败项 =="
fi
exit "${fail}"
