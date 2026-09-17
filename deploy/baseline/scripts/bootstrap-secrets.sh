#!/usr/bin/env bash
# ============================================================
# bootstrap-secrets.sh —— 集群侧密钥引导/校验（AP-11 §6.7 配置分层 v2）
# 密钥仅存集群 Secret；仓库只留 *.example 模板（密钥出库，#22）。
# 逐对象逐键「存在且非空」校验：缺哪个列哪个，再逐个补（read -s 不回显）。
# 用法:
#   ./scripts/bootstrap-secrets.sh          # 只校验报告（缺啥列啥，不写）
#   ./scripts/bootstrap-secrets.sh --fix    # 补缺失对象/键（交互输入）
# 前置: kubectl 上下文正确
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
NS="${NS:-agents}"
KUBECTL="${KUBECTL:-kubectl}"
FIX="${1:-}"

# 对象 → 必需键（与 *.example 模板同步维护；happy 退役 #56：master-secret 移除，
# 对象名 happy-secrets 保留——现为 worker 共享 secrets：codex-ws-token/paseo-password；
# #139 tunnel 退役：tunnel-token 不再必需，存量键可留待集群侧清理）
REQUIRED_happy="codex-ws-token paseo-password"
# llm 的必需键不变；可选预置上游组键 upstream-<alias>-base-url / -api-key
# （ADR 0010 / #146）由集群侧按需 patch，本脚本不创建也不校验。
REQUIRED_llm="upstream-base-url upstream-api-key admin-token"
# 敏感键（read -s 不回显）；upstream-base-url 非密钥，可见输入且带默认值
SENSITIVE="codex-ws-token paseo-password upstream-api-key admin-token"

node_ip() {
  "${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || true
}

# key_present <secret> <key>：data.<key> 存在、非空、非 base64("")
key_present() {
  local v
  v="$("${KUBECTL}" -n "${NS}" get secret "$1" -o "jsonpath={.data.$2}" 2>/dev/null)" || true
  [ -n "${v}" ] && [ "${v}" != "Og==" ]
}

declare -A MISSING=()

echo "== 校验 namespace ${NS} 的必需 Secret =="
for obj in happy-secrets llm-gateway-secrets; do
  if ! "${KUBECTL}" -n "${NS}" get secret "${obj}" >/dev/null 2>&1; then
    echo "  [缺对象] ${obj}"
    case "${obj}" in
      happy-secrets) keys="${REQUIRED_happy}" ;;
      *)             keys="${REQUIRED_llm}" ;;
    esac
    for k in ${keys}; do MISSING["${obj}/${k}"]=1; done
  else
    case "${obj}" in
      happy-secrets) keys="${REQUIRED_happy}" ;;
      *)             keys="${REQUIRED_llm}" ;;
    esac
    for k in ${keys}; do
      if ! key_present "${obj}" "${k}"; then
        echo "  [缺键]   ${obj}: ${k}（不存在或为空）"
        MISSING["${obj}/${k}"]=1
      fi
    done
  fi
done

if [ "${#MISSING[@]}" -eq 0 ]; then
  echo "== 全部必需键就绪，无需引导 =="
  exit 0
fi

if [ "${FIX}" != "--fix" ]; then
  echo "== 存在缺失（${#MISSING[@]} 项）；补齐执行: $0 --fix =="
  exit 1
fi

# --fix：逐项补（patch 优先；对象整体缺失时退回 create）
NODE_IP="$(node_ip)"
for id in "${!MISSING[@]}"; do
  obj="${id%%/*}"; key="${id#*/}"
  echo ">> 补 ${obj}: ${key}"
  if [ "${key}" = "upstream-base-url" ]; then
    default="http://${NODE_IP}:3000"
    read -r -p "  值（回车用默认 ${default}）: " val
    val="${val:-${default}}"
  elif echo "${SENSITIVE}" | grep -qw "${key}"; then
    read -rs -p "  值（敏感，输入不回显）: " val; echo
    if [ -z "${val}" ]; then echo "  空值，跳过"; continue; fi
  else
    read -r -p "  值: " val
  fi
  if ! "${KUBECTL}" -n "${NS}" patch secret "${obj}" \
      -p "{\"stringData\":{\"${key}\":\"${val}\"}}" 2>/dev/null; then
    "${KUBECTL}" -n "${NS}" create secret generic "${obj}" --from-literal="${key}=${val}"
  fi
done

echo "== 补写完成，复跑校验 =="
exec "${SELF}/bootstrap-secrets.sh"
