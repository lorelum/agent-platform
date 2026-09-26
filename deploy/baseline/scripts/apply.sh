#!/usr/bin/env bash
# ============================================================
# apply.sh —— 部署基线到 namespace agents
# 用法:
#   ./apply.sh all      ns + secrets 校验 + 网关 + paseo ingress
#   ./apply.sh infra    ns + secrets 校验 + 网关 + paseo ingress
#   ./apply.sh status   概览
# 前置: kubectl 上下文正确；密钥由 bootstrap-secrets.sh 在集群侧创建
#       （密钥出库 #22：apply 不再触碰 Secret，只做存在性校验）
# 网关 = Go 版 v2（ADR 0003 / #66；自切换 PR 起接管稳定名，nginx 已退役）
# worker 供给面已退役（#110：控制面接管；存量 worker 经 adopt 纳管，
# apply 不再部署 worker——本脚本只管基础设施）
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

check_secrets() {
  # 逐对象逐键校验（缺则报错并指向 bootstrap；不写任何值）
  "${SELF}/bootstrap-secrets.sh"
}

# split_gateway_manifest <manifest> <base-out> <switch-out>：
# 按 --- 分割多文档 YAML。稳定数据面 Service（kind: Service 且 name: gateway）
# 单独进 switch-out，其余（Deployment/RBAC/NP/admin Service）进 base-out。
# 切换纪律（PR #70 review F1）：工作负载先就绪，稳定 Service 的 selector 最后切。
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

# wait_gateway_endpoints：稳定 Service 出现可用 endpoint（Ready pod 附着）
wait_gateway_endpoints() {
  local i ip
  for i in 1 2 3 4 5; do
    ip="$("${KUBECTL}" -n "${NS}" get endpoints gateway \
      -o jsonpath='{.subsets[*].addresses[*].ip}' 2>/dev/null || true)"
    [ -n "${ip}" ] && return 0
    sleep 2
  done
  return 1
}

apply_gateway() {
  # Go 网关 v2（ADR 0003 / #66）接管稳定名 gateway:8080。
  # 分阶段切换（review F1：稳定 Service 不得在目标 Deployment 就绪前切 selector）：
  #   阶段 1  base：Deployment/RBAC/NP/admin Service——selector 仍指 nginx，零影响
  #   阶段 2  rollout status 确认 v2 Ready（失败即中止，流量未动）
  #   阶段 3  switch：稳定 Service selector 原子切到 v2（副本已 Ready，endpoints 即刻附着）
  #   阶段 4  endpoints 校验：空则 selector 自动弹回 nginx 并报错（nginx 未动，继续服务）
  #   阶段 5  幂等退役 nginx 对象（svc gateway 不删——同名接管对象）
  local rendered base sw node_ip orig_selector now_sel
  # 双栈节点 jsonpath 会空格连接返回 v4+v6 两个 InternalIP（RKE2 core-01 实测），
  # 整体塞进 sed 会渲染非法 CIDR——NP 矩阵 IPv4-only（ADR 0004），确定性取 v4
  node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}' | tr ' ' '\n' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$' | head -1)"
  if [ -z "${node_ip}" ]; then
    echo "无法解析节点 IPv4 InternalIP（llm-gateway-v2 的 NetworkPolicy 渲染需要它）" >&2
    exit 1
  fi
  rendered="$(mktemp)"; base="$(mktemp)"; sw="$(mktemp)"
  trap 'rm -f "${rendered}" "${base}" "${sw}"' RETURN
  sed "s/__NODE_IP__/${node_ip}/g" "${MANIFESTS}/llm-gateway-v2.yaml" > "${rendered}"
  split_gateway_manifest "${rendered}" "${base}" "${sw}"

  "${KUBECTL}" -n "${NS}" apply -f "${base}"
  "${KUBECTL}" -n "${NS}" rollout status deployment/llm-gateway-v2 --timeout=300s

  # 切换前记录当前 selector：回弹按实际旧目标恢复（不硬编码 app=llm-gateway——
  # 对已切换集群重复 apply 时旧目标就是 v2 自身，弹回 nginx 反而指向已删对象）
  orig_selector="$("${KUBECTL}" -n "${NS}" get svc gateway \
    -o jsonpath='{.spec.selector.app}' 2>/dev/null || true)"
  "${KUBECTL}" -n "${NS}" apply -f "${sw}"

  if ! wait_gateway_endpoints; then
    now_sel="$("${KUBECTL}" -n "${NS}" get svc gateway \
      -o jsonpath='{.spec.selector.app}' 2>/dev/null || true)"
    if [ -n "${orig_selector}" ] && [ "${now_sel}" != "${orig_selector}" ]; then
      if "${KUBECTL}" -n "${NS}" patch svc gateway \
          -p "{\"spec\":{\"selector\":{\"app\":\"${orig_selector}\"}}}" >/dev/null 2>&1 \
         && [ "$("${KUBECTL}" -n "${NS}" get svc gateway -o jsonpath='{.spec.selector.app}' 2>/dev/null)" = "${orig_selector}" ]; then
        echo "gateway endpoints 切换后为空：selector 已核实弹回 app=${orig_selector}（原目标继续服务）；排查 v2 后重试" >&2
      else
        echo "[CRITICAL] gateway endpoints 为空且 selector 回弹失败/未核实——稳定入口无可用 endpoint，立即人工处置：kubectl -n ${NS} get svc,endpoints gateway" >&2
      fi
    else
      echo "[CRITICAL] gateway endpoints 切换后为空（无先序 selector 可回弹）——立即人工处置：kubectl -n ${NS} get svc,endpoints gateway" >&2
    fi
    exit 1
  fi

  "${KUBECTL}" -n "${NS}" delete deployment/llm-gateway \
    networkpolicy/llm-gateway-egress --ignore-not-found
}

apply_paseo_ingress() {
  # paseo 手机通道入口 = 集群私有内网域（#193 迁移）：CoreDNS rewrite
  # *.internal.lorelum.com → 私有 Traefik websecureinternal → IngressRoute
  # 通配 *.agent.internal.lorelum.com（接线见 manifests/paseo-ingress.yaml）
  # fail-closed：证书 Secret 前置校验——缺失时 IngressRoute 仍 apply 成功，
  # 但 Traefik 仅日志报 secret not found、症状在手机侧 TLS 失败（错误离
  # 症状远）。证书由 infra-gitops 侧 cert-manager Certificate 签发落位
  #（*.agent.internal.lorelum.com 通配，单一源自动续期——就位检查见迁移
  # runbook；apply.sh 只消费不创建）
  # 空的对象（无 tls.crt）也拒绝——存在性 + 内容双重校验
  local cert
  cert="$("${KUBECTL}" -n "${NS}" get secret agents-agent-internal-tls \
    -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)"
  if [ -z "${cert}" ]; then
    echo "缺 Secret agents-agent-internal-tls 或 tls.crt 为空（*.agent.internal.lorelum.com 通配证书，cert-manager 经 infra-gitops Certificate 供给）——就位步骤见迁移 runbook 前置项" >&2
    exit 1
  fi
  # worker-router Service 先于 IngressRoute：后端 Service 缺失 = Traefik 无
  # endpoint、手机侧 ws 直接 1006（迁移窗口实测缺口，service-before-route）
  "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/worker-router.yaml"
  "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/paseo-ingress.yaml"
}

show_status() {
  echo ">> pods:";      "${KUBECTL}" -n "${NS}" get pods -o wide
  echo ">> services:";  "${KUBECTL}" -n "${NS}" get svc
  echo ">> PVCs:";      "${KUBECTL}" -n "${NS}" get pvc
}

case "${TARGET}" in
  infra)
    echo ">> 部署基础设施（ns/secrets 校验/网关/paseo ingress）..."
    apply_namespace; check_secrets; apply_gateway; apply_paseo_ingress
    ;;
  all)
    echo ">> 部署基线基础设施全套..."
    apply_namespace; check_secrets; apply_gateway; apply_paseo_ingress
    ;;
  status)
    show_status
    ;;
  *)
    echo "用法: $0 {all|infra|status}"
    exit 1
    ;;
esac

echo ">> 完成。"
echo ">> 提示: 网关镜像内容变更须按 SOP 在同一 PR 内 bump manifest tag"
echo "        （llm-gateway-v2.yaml）；worker 镜像升级 = 发布 PR 内预引"
echo "        CONTROL_PLANE_WORKER_IMAGE_TAG（v2.15 起三线统一 tag pin）。"
