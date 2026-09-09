#!/usr/bin/env bash
# ============================================================
# apply.sh —— 部署基线到 namespace agents
# 用法:
#   ./apply.sh all      ns + config + secrets 校验 + 网关 + 中继 + 全部 worker
#   ./apply.sh infra    ns + config + secrets 校验 + 网关 + cloudflared
#   ./apply.sh workers  全部已生成的 codex-worker-*.yaml
#   ./apply.sh status   概览
# 前置: kubectl 上下文正确；密钥由 bootstrap-secrets.sh 在集群侧创建
#       （密钥出库 #22：apply 不再触碰 Secret，只做存在性校验）
# 网关 = Go 版 v2（ADR 0003 / #66；自切换 PR 起接管稳定名，nginx 已退役）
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

apply_config() {
  # ConfigMap 从源文件生成（单一事实源 = config/ 目录）
  #   config.toml      → codex 配置（/etc/codex-config/config.toml，热读）
  #   model-catalog.json → codex 模型目录（context_window/思考档位；model_catalog_json 指向）
  #   paseo-config.json → paseo daemon 配置模板（worker 首启写入 /root/.paseo/config.json）
  "${KUBECTL}" -n "${NS}" create configmap codex-config \
    --from-file=config.toml="${BASELINE}/config/codex-config.toml" \
    --from-file=model-catalog.json="${BASELINE}/config/model-catalog.json" \
    --from-file=paseo-config.json="${BASELINE}/config/paseo-config.json" \
    --dry-run=client -o yaml | "${KUBECTL}" apply -f -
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
  node_ip="$("${KUBECTL}" get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
  if [ -z "${node_ip}" ]; then
    echo "无法解析节点 InternalIP（llm-gateway-v2 的 NetworkPolicy 渲染需要它）" >&2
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

apply_relay() {
  # happy 已退役（#56）；隧道客户端仍部署（paseo 手机通道 + 未来平台入口）
  "${KUBECTL}" -n "${NS}" apply -f "${MANIFESTS}/cloudflared.yaml"
  "${KUBECTL}" -n "${NS}" rollout status deployment/cloudflared --timeout=600s
}

worker_manifests() {
  # codex-worker-*.yaml（template 是点号命名，不会被此 glob 命中）
  ls "${MANIFESTS}"/codex-worker-*.yaml 2>/dev/null || true
}

apply_workers() {
  local files
  files="$(worker_manifests)"
  [ -n "${files}" ] || { echo "没有已生成的 worker manifest（先跑 gen-workers.sh）"; exit 1; }
  # kubectl apply 不接受 -f a.yaml b.yaml 形式的多文件（第二个起成裸位置参数被拒）；
  # 逐文件 apply（B5 首次两实例时实测暴露）
  # shellcheck disable=SC2086
  for f in ${files}; do
    "${KUBECTL}" -n "${NS}" apply -f "${f}"
  done
  # 冷拉一次 worker 镜像实测 ~5min（:main 可变 tag + Always → 每 digest 全量），
  # 窗口须覆盖；PR #7 收敛时 300s 曾假阴性超时（实际滚动成功）
  for d in $("${KUBECTL}" -n "${NS}" get deploy -l app=codex-worker -o name); do
    "${KUBECTL}" -n "${NS}" rollout status "${d}" --timeout=900s
  done
}

show_status() {
  echo ">> pods:";      "${KUBECTL}" -n "${NS}" get pods -o wide
  echo ">> services:";  "${KUBECTL}" -n "${NS}" get svc
  echo ">> PVCs:";      "${KUBECTL}" -n "${NS}" get pvc
}

case "${TARGET}" in
  infra)
    echo ">> 部署基础设施（ns/config/secrets 校验/网关/中继）..."
    apply_namespace; apply_config; check_secrets; apply_gateway; apply_relay
    ;;
  workers)
    echo ">> 部署全部 worker..."
    # worker 依赖 codex-config ConfigMap（provider 块 = 进程启动读）；
    # PR② 落地实测：跳过 config 的 workers 目标会滚出读旧配置的 pod
    # （Missing OPENAI_API_KEY）。幂等前置，零成本。
    apply_config
    apply_workers
    ;;
  all)
    echo ">> 部署基线全套..."
    apply_namespace; apply_config; check_secrets; apply_gateway; apply_relay; apply_workers
    ;;
  status)
    show_status
    ;;
  *)
    echo "用法: $0 {all|infra|workers|status}"
    exit 1
    ;;
esac

echo ">> 完成。"
echo ">> 提示: 镜像内容变更（Dockerfile/supervisord.conf 等）必须按 SOP 在同一 PR 内"
echo "        bump manifest image tag——apply 经 Deployment template 变化触发滚动；"
echo "        不要复用旧不可变 tag 再手动 rollout restart（重启仍拉旧镜像）。"
