#!/usr/bin/env bash
# ============================================================
# rollback.sh —— 双档回滚（AP-08 Q2；worker 供给面已退役 #110，只回滚基础设施）
#   快档: ./rollback.sh undo [deployment ...]
#         rollout undo 回退上一 ReplicaSet（默认 = 基线基础设施 deployment）
#   慢档: ./rollback.sh tag <git-tag>
#         git checkout 旧 tag → 按 manifests 重apply（secrets-exclude）→ 切回原分支
#         （旧 tag 的 manifests 引用旧镜像 tag，镜像与清单同步回退）
# worker 不在回滚范围（控制面供给/纳管，#110）：即使回滚到含 worker manifest 的
#   旧 tag 也不重apply——会与控制面 reconcile 期望态（env digest/replicas）对拍
#   互殴；worker 镜像回退走控制面 env digest 路径（见 baseline/README 升级路径）。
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

# 网关临时渲染文件（tag 档 apply_without_secrets 用）。全局命名以使 EXIT trap
# 在 errexit 中止路径也能清理——RETURN trap 在 errexit 中止时不触发（实测），
# 函数局部变量在中止后对 trap 不可见。
GW_RENDERED=""; GW_BASE=""; GW_SWITCH=""
cleanup_gateway_tmp() {
  { [ -n "${GW_RENDERED}" ] && rm -f "${GW_RENDERED}" "${GW_BASE}" "${GW_SWITCH}"; } || true
}

# infra_deployments 基线基础设施 deployment（网关）；worker 不在列（#110）；
# cloudflared 已全线退役（#139：manifest 删除，标签查询同步收窄）。
infra_deployments() {
  "${KUBECTL}" -n "${NS}" get deploy -l 'app=llm-gateway-v2' \
    -o jsonpath='{.items[*].metadata.name}'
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

# 在已 checkout 的旧 tag 树内执行：ns → 网关(若有) → paseo ingress（若有），
# 显式跳过一切 Secret 文件（secrets.enc.yaml / secrets.yaml / *.example）
# 与 worker manifest（#110：控制面管辖，回滚不触碰）
apply_without_secrets() {
  "${KUBECTL}" apply -f "${MANIFESTS}/namespace.yaml"

  local f deploy node_ip orig_selector now_sel ip i
  # 临时文件三件套函数级复用（全局变量，见文件头注释）；EXIT trap 兜底清理
  # 覆盖 return 1 与 errexit 中止两类失败路径（review F2）
  GW_RENDERED="$(mktemp)"; GW_BASE="$(mktemp)"; GW_SWITCH="$(mktemp)"
  # 网关：兼容三种 tag 形态（v2 接管前 = 仅 llm-gateway.yaml/nginx；验证期
  # tag 两者并存——旧 v2 manifest 的数据面 Service 名是 gateway-v2，拆分器
  # 归入 base 且 switch 为空，apply 前按 kind 判空跳过；切换后 = 仅 v2）。
  # 回滚同切换纪律（PR #70 review F1/F2）：工作负载先 Ready，再切稳定
  # Service selector；endpoint 校验失败时按切换前记录的原 selector 核实
  # 回弹并 return 1（由调用方经 EXIT trap 恢复分支后中止，不静默"成功"）。
  # 回滚到旧 tag 时 v2 对象残留无害（旁路不接流量，可手动 delete 清理）
  for f in llm-gateway llm-gateway-v2; do
    [ -f "${MANIFESTS}/${f}.yaml" ] || continue
    deploy="${f}"
    : > "${GW_BASE}"; : > "${GW_SWITCH}"   # 拆分器以 >> 追加写，逐轮复用前显式清空
    if grep -q '__NODE_IP__' "${MANIFESTS}/${f}.yaml"; then
      node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
      sed "s/__NODE_IP__/${node_ip}/g" "${MANIFESTS}/${f}.yaml" > "${GW_RENDERED}"
    else
      cp "${MANIFESTS}/${f}.yaml" "${GW_RENDERED}"
    fi
    split_gateway_manifest "${GW_RENDERED}" "${GW_BASE}" "${GW_SWITCH}"
    "${KUBECTL}" -n "${NS}" apply -f "${GW_BASE}"
    "${KUBECTL}" -n "${NS}" rollout status "deployment/${deploy}" --timeout=300s
    if grep -q '^kind:' "${GW_SWITCH}"; then
      # 切换前记录当前 selector：回弹按实际旧目标恢复（不硬编码）
      orig_selector="$("${KUBECTL}" -n "${NS}" get svc gateway \
        -o jsonpath='{.spec.selector.app}' 2>/dev/null || true)"
      "${KUBECTL}" -n "${NS}" apply -f "${GW_SWITCH}"
      ip=""
      for i in 1 2 3 4 5; do
        ip="$("${KUBECTL}" -n "${NS}" get endpoints gateway \
          -o jsonpath='{.subsets[*].addresses[*].ip}' 2>/dev/null || true)"
        [ -n "${ip}" ] && break
        sleep 2
      done
      if [ -z "${ip}" ]; then
        now_sel="$("${KUBECTL}" -n "${NS}" get svc gateway \
          -o jsonpath='{.spec.selector.app}' 2>/dev/null || true)"
        if [ -n "${orig_selector}" ] && [ "${now_sel}" != "${orig_selector}" ]; then
          if "${KUBECTL}" -n "${NS}" patch svc gateway \
              -p "{\"spec\":{\"selector\":{\"app\":\"${orig_selector}\"}}}" >/dev/null 2>&1 \
             && [ "$("${KUBECTL}" -n "${NS}" get svc gateway -o jsonpath='{.spec.selector.app}' 2>/dev/null)" = "${orig_selector}" ]; then
            echo ">> gateway 回滚后无 endpoint：selector 已核实弹回 app=${orig_selector}；排查后重试" >&2
          else
            echo ">> [CRITICAL] gateway 回滚后无 endpoint 且 selector 回弹失败/未核实——稳定入口无可用 endpoint，立即人工处置：kubectl -n ${NS} get svc,endpoints gateway" >&2
          fi
        else
          echo ">> [CRITICAL] gateway 回滚后无 endpoint（无先序 selector 可回弹）——立即人工处置：kubectl -n ${NS} get svc,endpoints gateway" >&2
        fi
        return 1
      fi
    fi
  done

  # happy-server 已退役（#56，manifest 删除）；cloudflared 已全线退役（#139，
  # manifest 删除）——paseo 入口 = worker-router Service + Traefik IngressRoute
  # （#193 集群私有内网线；老 tag 树内为其历史形态，按"若有"守卫自适应）
  [ -f "${MANIFESTS}/worker-router.yaml" ] \
    && "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/worker-router.yaml"
  [ -f "${MANIFESTS}/paseo-ingress.yaml" ] \
    && "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/paseo-ingress.yaml"
  # worker manifest 不 apply（#110：控制面管辖；旧 tag 树内的 worker 文件跳过）

  for d in $(infra_deployments); do
    "${KUBECTL}" -n "${NS}" rollout status "deployment/${d}" --timeout=900s
  done
}

case "${MODE}" in
  undo)
    shift || true
    targets=("$@")
    [ "${#targets[@]}" -eq 0 ] && read -ra targets <<< "$(infra_deployments)"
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
    # EXIT trap 保证任何失败中止（含 apply_without_secrets 内部的 set -e 失败与
    # endpoint 校验 return 1）都会尝试切回原分支——不得把工作树遗留在旧 tag 上。
    # 注意：不能改写成 "if apply_without_secrets" 形态——if 条件上下文会禁用
    # 函数体内全部 errexit（实测：内部 kubectl 失败将静默继续执行）。
    # 恢复失败不吞错（review F1）：CRITICAL + 处置指引；恢复后回读核实分支名。
    # EXIT trap 语境下非零返回不影响"失败"事实（退出码本就非零）；
    # 成功路径显式 || exit 1。
    restore_branch() {
      if git -C "${BASELINE}/../.." checkout --quiet "${BRANCH}" \
         && [ "$(git -C "${BASELINE}/../.." rev-parse --abbrev-ref HEAD 2>/dev/null)" = "${BRANCH}" ]; then
        return 0
      fi
      echo ">> [CRITICAL] 无法恢复原分支 ${BRANCH}（工作树停留在 ${TAG} / detached HEAD），立即人工处置：git -C <repo> checkout ${BRANCH}" >&2
      return 1
    }
    # EXIT trap 链：先清临时文件、再恢复分支——覆盖 errexit 中止 / return 1 /
    # 任何失败（RETURN trap 在 errexit 中止时不触发，实测，故统一挂 EXIT）
    trap 'cleanup_gateway_tmp; restore_branch' EXIT
    apply_without_secrets
    trap - EXIT
    cleanup_gateway_tmp
    restore_branch || exit 1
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
