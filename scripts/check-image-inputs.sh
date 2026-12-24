#!/usr/bin/env bash
# verify 过滤器用路径模式决定"重建还是复用前驱 sha tag"；漏配进镜像的输入
# 会导致 alias 把旧内容标成新提交（CI 全绿、产物错，#296）。本脚本机器验证各
# Go 镜像与共享运行定义的仓内依赖边界，依赖枚举失败时直接报错。
#
#  - control-plane：按 Linux/CGO_ENABLED=0 检查，仓内依赖必须落在 internal/controlplane/**、
#    internal/workercontract/**、contracts/agent-run/v1 与 contracts/sandbox/daemon/v1，禁止依赖 gateway 或 workerbridge
#  - ap-sandbox-daemon：按 Linux/CGO_ENABLED=0 检查，仅允许标准库、internal/sandboxdaemon/** 与
#    contracts/sandbox/daemon/v1，禁止直接或间接依赖 internal/controlplane/** 或 k8s.io/*
#  - llm-gateway：按 Linux/CGO_ENABLED=0 检查，仓内依赖必须只有 internal/gateway；新增对其它 internal 包的
#    依赖必须同步改 verify 过滤器（go.mod/go.sum 变更已触发重建，无需检查）
#  - worker-bridge：按 Linux/CGO_ENABLED=0 检查，仅允许 workerbridge/workercontract/contracts/agent-run/v1
#  - workercontract：按 Linux/CGO_ENABLED=0 检查，仅允许标准库、同目录定义与 contracts/agent-run/v1
# 用传递闭包（go list -deps）：凡进二进制的都算镜像输入。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

if ! cp_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/control-plane); then
  echo "control-plane 依赖闭包查询失败" >&2
  exit 1
fi
cp_extra=$(printf '%s\n' "$cp_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|contracts/sandbox/daemon/v1|internal/controlplane(/.*)?|internal/workercontract(/.*)?)$' || true)
if [ -n "$cp_extra" ]; then
  echo "control-plane 新增了未放行的仓内依赖（仅允许 internal/controlplane、internal/workercontract、contracts/agent-run/v1 与 contracts/sandbox/daemon/v1）："
  echo "$cp_extra"
  fail=1
fi

if ! sd_deps=$(GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./cmd/ap-sandbox-daemon); then
  echo "ap-sandbox-daemon 依赖闭包查询失败" >&2
  exit 1
fi
sd_extra=$(printf '%s\n' "$sd_deps" \
  | grep -v '^$' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(cmd/ap-sandbox-daemon|contracts/sandbox/daemon/v1|internal/sandboxdaemon(/.*)?)$' || true)
if [ -n "$sd_extra" ]; then
  echo "ap-sandbox-daemon 仅允许标准库、internal/sandboxdaemon 与 contracts/sandbox/daemon/v1（严禁依赖 internal/controlplane 或 k8s.io/*）："
  echo "$sd_extra"
  fail=1
fi

if ! gw_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/llm-gateway); then
  echo "llm-gateway 依赖闭包查询失败" >&2
  exit 1
fi
gw_extra=$(printf '%s\n' "$gw_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/internal/gateway(/.*)?$' || true)
if [ -n "$gw_extra" ]; then
  echo "llm-gateway 新增了仓内依赖（verify 只覆盖 internal/gateway + go.mod/go.sum），请同步改 ci.yml 过滤器："
  echo "$gw_extra"
  fail=1
fi

if ! bridge_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/worker-bridge); then
  echo "worker-bridge 依赖闭包查询失败" >&2
  exit 1
fi
bridge_extra=$(printf '%s\n' "$bridge_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|internal/workerbridge(/.*)?|internal/workercontract(/.*)?)$' || true)
if [ -n "$bridge_extra" ]; then
  echo "worker-bridge 新增了仓内依赖（resident-worker 仅允许 workerbridge/workercontract 输入），请同步检查 Dockerfile 与 ci.yml 过滤器："
  echo "$bridge_extra"
  fail=1
fi

if ! contract_deps=$(GOOS=linux CGO_ENABLED=0 go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/workercontract/...); then
  echo "workercontract 依赖闭包查询失败" >&2
  exit 1
fi
contract_extra=$(printf '%s\n' "$contract_deps" \
  | grep -v '^$' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|internal/workercontract(/.*)?)$' || true)
if [ -n "$contract_extra" ]; then
  echo "workercontract 仅允许依赖标准库、同目录定义与 contracts/agent-run/v1："
  echo "$contract_extra"
  fail=1
fi

# resident-worker: workers/resident/** + workers/ops-runtime/**, bridge Go inputs, and resident-agents.json;
# resident asset images: agents/<id>/resident/** driven by resident-agents.json (plus OMP's shared recipe).
# COPY inputs must stay inside these roots; the shared base must not install Codex.
# Parse COPY sources so a cross-owner move cannot silently reuse a stale sha image.
bash deploy/paseo/fetch-source.sh deploy/paseo/source.env

python3 - <<'PY'
import json
import posixpath
import shlex
import sys
from pathlib import Path

sys.path.insert(0, str(Path("scripts").resolve()))
import resident_agents

manifest_path = resident_agents.MANIFEST_RELPATH
inputs = {
    "workers/resident/Dockerfile": ("workers/resident/", "workers/ops-runtime/"),
}
for agent in resident_agents.load(Path.cwd()):
    agent_id = agent["id"]
    dockerfile = f"agents/{agent_id}/resident/Dockerfile"
    if not Path(dockerfile).is_file():
        raise SystemExit(f"{manifest_path}: missing resident asset Dockerfile {dockerfile}")
    inputs[dockerfile] = (f"agents/{agent_id}/resident/",)

def parse_copy_sources(line):
    stripped = line.lstrip()
    rest = stripped[4:].lstrip()
    while rest.startswith("--"):
        token_end = 0
        while token_end < len(rest) and not rest[token_end].isspace():
            token_end += 1
        flag = rest[:token_end]
        if flag.startswith("--from="):
            return []
        rest = rest[token_end:].lstrip()
    if rest.startswith("["):
        items = json.loads(rest)
        if not isinstance(items, list) or len(items) < 2 or not all(isinstance(x, str) for x in items):
            raise SystemExit(f"Invalid JSON-form COPY instruction: {line}")
        return items[:-1]
    words = shlex.split(rest, comments=True)
    return words[:-1]

def normalize_source(raw):
    cleaned = raw.lstrip("/")
    norm = posixpath.normpath(cleaned)
    if norm in ("", ".") or norm == ".." or norm.startswith("../"):
        raise SystemExit(f"COPY source escapes build context: {raw!r}")
    if cleaned.endswith("/") and not norm.endswith("/"):
        norm += "/"
    return norm

for filename, roots in inputs.items():
    stage = ""
    for line in Path(filename).read_text(encoding="utf-8").splitlines():
        if not line.lstrip().upper().startswith(("FROM ", "COPY ")):
            continue
        if line.lstrip().upper().startswith("FROM "):
            words = shlex.split(line, comments=True)
            stage = words[-1] if len(words) > 3 and words[-2].upper() == "AS" else ""
            continue
        sources = parse_copy_sources(line)
        for raw_source in sources:
            source = normalize_source(raw_source)
            if filename == "workers/resident/Dockerfile" and stage == "bridge-builder":
                if source in ("go.mod", "go.sum", "contracts/agent-run/v1/*.go") or source.startswith(
                    ("cmd/worker-bridge/", "internal/workerbridge/", "internal/workercontract/")
                ):
                    continue
            if filename == "workers/resident/Dockerfile" and source == manifest_path:
                continue
            if filename == "agents/omp/resident/Dockerfile" and source == "internal/workercontract/customruntime/custom-runtime.json":
                continue
            if filename == "workers/resident/Dockerfile" and source.startswith("workers/resident/test/"):
                raise SystemExit(f"{filename}: cannot include offline test fixtures in the resident artifact")
            if not source.startswith(roots):
                raise SystemExit(f"{filename}: COPY {raw_source} is outside its CI input filters {roots}")
for line in Path("deploy/platform/Dockerfile.ap-sandbox-daemon").read_text(encoding="utf-8").splitlines():
    if not line.lstrip().upper().startswith("COPY "):
        continue
    for raw_source in parse_copy_sources(line):
        source = normalize_source(raw_source)
        if source in ("go.mod", "go.sum", "contracts/sandbox/daemon/v1/*.go") or source.startswith(
            ("cmd/ap-sandbox-daemon/", "internal/sandboxdaemon/")
        ):
            continue
        raise SystemExit(f"deploy/platform/Dockerfile.ap-sandbox-daemon: COPY {raw_source} is outside its CI input filters")

base = json.loads(Path("workers/ops-runtime/package-lock.json").read_text(encoding="utf-8"))
assets = json.loads(Path("agents/codex/resident/package-lock.json").read_text(encoding="utf-8"))
if any(name.startswith("node_modules/@openai/codex") for name in base["packages"]):
    raise SystemExit("resident-worker must not install Codex")
if any(name in ("node_modules/@getpaseo/server", "node_modules/@getpaseo/cli") for name in base["packages"]):
    raise SystemExit("resident-worker must not install a local Paseo daemon")
if any(name.startswith("node_modules/@getpaseo/") for name in assets["packages"]):
    raise SystemExit("codex-assets must not duplicate Paseo")

paseo_env = dict(
    line.split("=", 1)
    for line in Path("deploy/paseo/source.env").read_text(encoding="utf-8").splitlines()
    if line and not line.startswith("#")
)
expected_ext_url = (
    f"https://raw.githubusercontent.com/{paseo_env['PASEO_REPO']}/{paseo_env['PASEO_COMMIT']}/"
    "packages/server/src/server/agent/providers/omp/integration-extension.ts"
)
resident_dockerfile = Path("workers/resident/Dockerfile").read_text(encoding="utf-8")
if expected_ext_url not in resident_dockerfile:
    raise SystemExit(
        "workers/resident/Dockerfile integration-extension.ts pin does not match deploy/paseo/source.env"
    )
PY

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "image input 边界检查通过"