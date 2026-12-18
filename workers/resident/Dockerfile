# Published resident Worker: mTLS bridge, system tools and operations runtime.
# Dependencies remain pinned by package.json and package-lock.json.
# --- builder: agent-runtime（TS dist + 生产依赖；构建上下文 = 仓库根）---
# Debian 13；builder/runtime 使用同一基础镜像，避免发行版漂移。
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS node-builder
FROM node-builder AS ops-dependencies
ARG NPM_REGISTRY=https://registry.npmjs.org
WORKDIR /src
COPY workers/ops-runtime/package.json workers/ops-runtime/package-lock.json ./agent-runtime/
RUN cd agent-runtime && npm ci --registry=${NPM_REGISTRY}

FROM ops-dependencies AS ts-builder
ARG NPM_REGISTRY=https://registry.npmjs.org
COPY workers/ops-runtime/tsconfig.json agent-runtime/
COPY workers/ops-runtime/src/ agent-runtime/src/
RUN cd agent-runtime && npx tsc && npm ci --omit=dev --registry=${NPM_REGISTRY}

# --- runtime ---
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS resident-base

# 构建时验证发行版；由 CI image-build 执行，不依赖宿主机系统版本。
RUN . /etc/os-release && test "$VERSION_ID" = 13 && test "$VERSION_CODENAME" = trixie \
    && node -e 'if (process.versions.node.split(".")[0] !== "24") process.exit(1)'

# 基本工具 + supervisord（进程托管）+ bubblewrap（codex 沙箱依赖）
RUN apt-get update && apt-get install -y --no-install-recommends \
      git curl ca-certificates python3 supervisor bubblewrap procps \
    && rm -rf /var/lib/apt/lists/*

# Fixed public CLI, fetched only at image build; no credential or native login state.
RUN curl -fsSL https://github.com/cli/cli/releases/download/v2.97.0/gh_2.97.0_linux_amd64.tar.gz -o /tmp/gh.tar.gz \
    && echo 'a2c9b8497e1f85b1ad0dfcb78b5a622e098801b8e461e459e88e1ee12f018112  /tmp/gh.tar.gz' | sha256sum -c - \
    && mkdir -p /opt/managed-github/config /usr/share/doc/agent-platform/licenses/gh \
    && tar -xzf /tmp/gh.tar.gz -C /tmp \
    && mv /tmp/gh_2.97.0_linux_amd64/bin/gh /opt/managed-github/gh \
    && install -m 0444 /tmp/gh_2.97.0_linux_amd64/LICENSE /usr/share/doc/agent-platform/licenses/gh/LICENSE \
    && chmod 0555 /usr/share/doc/agent-platform/licenses/gh \
    && rm -rf /tmp/gh.tar.gz /tmp/gh_2.97.0_linux_amd64 \
    && /opt/managed-github/gh --version
RUN curl -fsSL https://github.com/larksuite/cli/releases/download/v1.0.99/lark-cli-1.0.99-linux-amd64.tar.gz -o /tmp/lark.tar.gz \
    && echo 'fd29f51030dde6919b6ca9173bc87852d3846f253d198022ea2d9ee63527b945  /tmp/lark.tar.gz' | sha256sum -c - \
    && mkdir -p /opt/managed-lark /usr/share/doc/agent-platform/licenses/lark-cli \
    && tar -xzf /tmp/lark.tar.gz -C /opt/managed-lark lark-cli \
    && tar -xzf /tmp/lark.tar.gz -C /usr/share/doc/agent-platform/licenses/lark-cli LICENSE \
    && chmod 0444 /usr/share/doc/agent-platform/licenses/lark-cli/LICENSE \
    && chmod 0555 /usr/share/doc/agent-platform/licenses/lark-cli \
    && rm /tmp/lark.tar.gz \
    && /opt/managed-lark/lark-cli --version
COPY --chmod=755 workers/resident/gh /usr/local/bin/gh
COPY --chmod=755 workers/resident/git-credential-platform-github /usr/local/bin/git-credential-platform-github
COPY --chmod=755 workers/resident/lark-cli /usr/local/bin/lark-cli
# Host-scoped reset: native gh is the only managed GitHub HTTPS credential source.
RUN git config --system --add credential.https://github.com.helper '' \
    && git config --system --add credential.https://github.com.helper /usr/local/bin/git-credential-platform-github
ENV PATH="/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:${PATH}"

COPY workers/resident/supervisord.conf /etc/supervisor/supervisord.conf
COPY --chmod=0444 internal/workercontract/residentagents/resident-agents.json /etc/agent-platform/resident-agents.json
RUN python3 -I -c 'import json, pathlib; agents = json.loads(pathlib.Path("/etc/agent-platform/resident-agents.json").read_text(encoding="utf-8"))["agents"]; paths = [a["delivery"]["mountPath"] for a in agents]; assert paths and len(paths) == len(set(paths)) and all(p.startswith("/") and ".." not in pathlib.Path(p).parts and "\n" not in p for p in paths); pathlib.Path("/etc/agent-platform/resident-agent-paths").write_text("\n".join(paths) + "\n", encoding="utf-8")' \
    && chmod 0444 /etc/agent-platform/resident-agent-paths
COPY --chmod=755 workers/resident/resident-start /usr/local/bin/resident-start
COPY --chmod=755 workers/resident/mcp-config /usr/local/bin/mcp-config
COPY workers/resident/omp-plugin-inventory.mjs /usr/local/lib/omp-plugin-inventory.mjs
# OMP relocates data only; selected durable paths are linked by resident-start.
ENV XDG_DATA_HOME="/run/omp-data"
# 公共 worker 运维 runtime（容器内路径保持不变）
COPY --from=ts-builder /src/agent-runtime/dist /opt/agent-runtime/dist
COPY --from=ts-builder /src/agent-runtime/node_modules /opt/agent-runtime/node_modules

WORKDIR /workspace

FROM golang:1.26-alpine@sha256:5cb67f19c5e7994dcb80c074f7cfca8aeeada45bbdca035f73df269cefdcce61 AS bridge-builder
WORKDIR /src
COPY go.mod go.sum ./
COPY contracts/agent-run/v1/*.go contracts/agent-run/v1/
COPY cmd/worker-bridge/ cmd/worker-bridge/
COPY internal/workerbridge/ internal/workerbridge/
COPY internal/workercontract/ internal/workercontract/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /worker-bridge ./cmd/worker-bridge

FROM ops-dependencies AS omp-extension-builder
WORKDIR /src/agent-runtime
ADD https://raw.githubusercontent.com/OutsrYingq/paseo/d5b2cc1157454b314384fc8dcb7b7b5b6e7126a0/packages/server/src/server/agent/providers/omp/background-work-extension.ts ./background-work-extension.ts
RUN mkdir /extension \
    && node --input-type=module -e ' \
      import { copyFile } from "node:fs/promises"; \
      import { createOmpBackgroundWorkExtensionFile } from "./background-work-extension.ts"; \
      const asset = await createOmpBackgroundWorkExtensionFile(); \
      try { await copyFile(asset.path, "/extension/paseo-background-work.mjs"); } \
      finally { await asset.cleanup(); }' \
    && echo '49084960a54de6bd4f49231b0c724392020949f0ee620f18076bcf27c293c0b7  /extension/paseo-background-work.mjs' | sha256sum -c -

FROM node-builder AS terminal-builder
ARG NPM_REGISTRY=https://registry.npmjs.org
WORKDIR /terminal
COPY workers/resident/terminal/package*.json ./runtime/
RUN cd runtime && npm ci --omit=dev --registry=${NPM_REGISTRY}
RUN npm pack --registry=${NPM_REGISTRY} @getpaseo/server@0.18.2 \
    && echo 'f4875f7cbe2f0643d2815bb24f4166405b7db068c1e682c8bf0395b7ac2a4954b7878af50381e58bf2ad14f318431e44c87b17b6a8e11ee3c3db1d65754d1391  getpaseo-server-0.18.2.tgz' | sha512sum -c - \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=4 -C runtime package/dist/server/terminal-worker
# Reuse the verified release tarball for the six Desktop native skill bundles.
RUN mkdir /terminal/skills \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=4 -C /terminal/skills package/dist/server/skills \
    && test "$(find /terminal/skills -type f | wc -l)" -eq 6 \
    && test "$(find /terminal/skills -mindepth 2 ! -name SKILL.md | wc -l)" -eq 0 \
    && chmod -R a-w /terminal/skills
RUN mkdir /terminal/stock-hooks \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=3 -C /terminal/stock-hooks \
        package/dist/server/terminal/agent-hooks/agent-hook-installer.js \
        package/dist/server/terminal/agent-hooks/codex/codex.js \
        package/dist/server/terminal/agent-hooks/codex/codex-settings.js \
        package/dist/server/server/private-files.js \
    && printf '%s\n' '{"type":"module"}' > /terminal/stock-hooks/package.json \
    && chmod -R a-w /terminal/stock-hooks
RUN mkdir -p /terminal/licenses/paseo \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=1 -C /terminal/licenses/paseo package/LICENSE \
    && chmod 0444 /terminal/licenses/paseo/LICENSE \
    && chmod 0555 /terminal/licenses/paseo

FROM resident-base
# Keep Debian bwrap for lifecycle isolation, off PATH. Codex
# 0.169.0 only recognizes its bundled bwrap's procfs error for the nested fallback.
RUN install -d /usr/libexec/worker-bridge && mv /usr/bin/bwrap /usr/libexec/worker-bridge/bwrap
COPY --from=bridge-builder /worker-bridge /usr/local/bin/worker-bridge
RUN ln -s /usr/local/bin/worker-bridge /usr/local/bin/worker-terminal-shell
COPY --from=terminal-builder /terminal/runtime /opt/paseo-terminal
COPY workers/resident/terminal/ap-pty.mjs /opt/paseo-terminal/ap-pty.mjs
COPY --from=terminal-builder /terminal/stock-hooks /opt/paseo-terminal/stock-hooks
COPY --chmod=0555 workers/resident/terminal/codex-activity.ts /opt/paseo-terminal/codex-activity.ts
COPY --chmod=0444 workers/resident/terminal/codex-activity-pty.ts /opt/paseo-terminal/codex-activity-pty.ts
COPY --from=omp-extension-builder --chmod=0444 /extension/paseo-background-work.mjs /opt/paseo-worker-assets/paseo-background-work.mjs
COPY --from=terminal-builder /terminal/skills/ /opt/paseo-worker-assets/skills/
COPY --from=terminal-builder /terminal/licenses/paseo/ /usr/share/doc/agent-platform/licenses/paseo/
RUN chmod 0555 /usr/share/doc/agent-platform/licenses /usr/share/doc/agent-platform/licenses/paseo
COPY workers/resident/supervisord-bridge.conf /etc/supervisor/resident/program.conf
COPY workers/resident/worker_bridge_supervision.py /usr/lib/python3/dist-packages/worker_bridge_supervision.py
CMD ["/usr/local/bin/resident-start"]
