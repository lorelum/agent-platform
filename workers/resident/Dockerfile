# Published resident Worker: mTLS bridge, system tools and operations runtime.
# Dependencies remain pinned by package.json and package-lock.json.
# --- builder: agent-runtime（TS dist + 生产依赖，#92；构建上下文 = 仓库根）---
# npm 源走 npmmirror（#150 自托管 runner 实测：ap-ci-1 上本镜像构建 10m37s，
# 大头是 npmjs 国际链路下载）。lockfile 的 integrity 字段由 npm ci 逐包校验，
# 换源只改下载通道、不改安装内容（镜像 bytes 不受影响）。
# Debian 13；builder/runtime 使用同一基础镜像，避免发行版漂移。
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS ts-builder
WORKDIR /src
COPY workers/ops-runtime/package.json workers/ops-runtime/package-lock.json ./agent-runtime/
RUN cd agent-runtime && npm ci --registry=https://registry.npmmirror.com
COPY workers/ops-runtime/tsconfig.json agent-runtime/
COPY workers/ops-runtime/src/ agent-runtime/src/
RUN cd agent-runtime && npx tsc && npm ci --omit=dev --registry=https://registry.npmmirror.com

# --- runtime ---
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS resident-base

# 构建时验证发行版；由 CI image-build 执行，不依赖宿主机系统版本。
RUN . /etc/os-release && test "$VERSION_ID" = 13 && test "$VERSION_CODENAME" = trixie \
    && node -e 'if (process.versions.node.split(".")[0] !== "24") process.exit(1)'

# 基本工具 + supervisord（进程托管）+ bubblewrap（codex 沙箱依赖，AP-03 §5）
#   procps: ps —— paseo daemon 进程注册表 reconcile 依赖（spike 实测：无 ps → spawn ps ENOENT crash，#32）
#   lbzip2 —— paseo 本地语音模型包 .tar.bz2 解压（#92 live 实测缺包 → Model download failed）
RUN apt-get update && apt-get install -y --no-install-recommends \
      git curl ca-certificates python3 supervisor bubblewrap procps lbzip2 \
    && rm -rf /var/lib/apt/lists/*

# Fixed public CLI, fetched only at image build; no credential or native login state.
RUN curl -fsSL https://github.com/cli/cli/releases/download/v2.97.0/gh_2.97.0_linux_amd64.tar.gz -o /tmp/gh.tar.gz \
    && echo 'a2c9b8497e1f85b1ad0dfcb78b5a622e098801b8e461e459e88e1ee12f018112  /tmp/gh.tar.gz' | sha256sum -c - \
    && mkdir -p /opt/managed-github/config \
    && tar -xzf /tmp/gh.tar.gz -C /tmp \
    && mv /tmp/gh_2.97.0_linux_amd64/bin/gh /opt/managed-github/gh \
    && rm -rf /tmp/gh.tar.gz /tmp/gh_2.97.0_linux_amd64 \
    && /opt/managed-github/gh --version
COPY --chmod=755 workers/resident/gh /usr/local/bin/gh
COPY --chmod=755 workers/resident/git-credential-platform-github /usr/local/bin/git-credential-platform-github
RUN curl -fsSL https://github.com/larksuite/cli/releases/download/v1.0.99/lark-cli-1.0.99-linux-amd64.tar.gz -o /tmp/lark.tar.gz \
    && echo 'fd29f51030dde6919b6ca9173bc87852d3846f253d198022ea2d9ee63527b945  /tmp/lark.tar.gz' | sha256sum -c - \
    && mkdir -p /opt/managed-lark \
    && tar -xzf /tmp/lark.tar.gz -C /opt/managed-lark lark-cli \
    && rm /tmp/lark.tar.gz \
    && /opt/managed-lark/lark-cli --version
COPY --chmod=755 workers/resident/lark-cli /usr/local/bin/lark-cli
# Host-scoped reset: native gh is the only managed GitHub HTTPS credential source.
RUN git config --system --add credential.https://github.com.helper '' \
    && git config --system --add credential.https://github.com.helper /usr/local/bin/git-credential-platform-github
ENV PATH="/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:${PATH}"

COPY workers/resident/supervisord.conf /etc/supervisor/supervisord.conf
COPY --chmod=755 workers/resident/resident-start /usr/local/bin/resident-start
COPY --chmod=755 workers/resident/mcp-config /usr/local/bin/mcp-config
COPY workers/resident/omp-plugin-inventory.mjs /usr/local/lib/omp-plugin-inventory.mjs
# OMP relocates data only; selected durable paths are linked by resident-start.
ENV XDG_DATA_HOME="/run/omp-data"
# 公共 worker 运维 runtime（容器内路径保持不变）
COPY --from=ts-builder /src/agent-runtime/dist /opt/agent-runtime/dist
COPY --from=ts-builder /src/agent-runtime/node_modules /opt/agent-runtime/node_modules

WORKDIR /workspace
# Speech archives unpack in the background; host-wide lbzip2 fan-out can starve
# OMP's first RPC handshake under the worker's CPU quota.
ENV LBZIP2="-n1"

FROM golang:1.26-alpine@sha256:5cb67f19c5e7994dcb80c074f7cfca8aeeada45bbdca035f73df269cefdcce61 AS bridge-builder
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/worker-bridge/ cmd/worker-bridge/
COPY internal/workerbridge/ internal/workerbridge/
RUN CGO_ENABLED=0 go build -trimpath -o /worker-bridge ./cmd/worker-bridge

FROM ts-builder AS omp-extension-builder
WORKDIR /src/agent-runtime
ADD https://raw.githubusercontent.com/OutsrYingq/paseo/7762ce06398a365a31befd507da9319d0175b6b6/packages/server/src/server/agent/providers/omp/background-work-extension.ts ./background-work-extension.ts
RUN mkdir /extension \
    && node --input-type=module -e ' \
      import { copyFile } from "node:fs/promises"; \
      import { createOmpBackgroundWorkExtensionFile } from "./background-work-extension.ts"; \
      const asset = await createOmpBackgroundWorkExtensionFile(); \
      try { await copyFile(asset.path, "/extension/paseo-background-work.mjs"); } \
      finally { await asset.cleanup(); }' \
    && echo '49084960a54de6bd4f49231b0c724392020949f0ee620f18076bcf27c293c0b7  /extension/paseo-background-work.mjs' | sha256sum -c -

FROM ts-builder AS terminal-builder
WORKDIR /terminal
COPY workers/resident/terminal/package*.json ./runtime/
RUN cd runtime && npm ci --omit=dev --registry=https://registry.npmjs.org
RUN npm pack --registry=https://registry.npmjs.org @getpaseo/server@0.18.2 \
    && echo 'f4875f7cbe2f0643d2815bb24f4166405b7db068c1e682c8bf0395b7ac2a4954b7878af50381e58bf2ad14f318431e44c87b17b6a8e11ee3c3db1d65754d1391  getpaseo-server-0.18.2.tgz' | sha512sum -c - \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=4 -C runtime package/dist/server/terminal-worker
# Reuse the verified release tarball for the six Desktop native skill bundles.
RUN mkdir /terminal/skills \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=4 -C /terminal/skills package/dist/server/skills \
    && test "$(find /terminal/skills -type f | wc -l)" -eq 6 \
    && test "$(find /terminal/skills -mindepth 2 ! -name SKILL.md | wc -l)" -eq 0 \
    && test ! -e /terminal/skills/paseo-worker-orchestration \
    && chmod -R a-w /terminal/skills
RUN mkdir /terminal/stock-hooks \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=3 -C /terminal/stock-hooks \
        package/dist/server/terminal/agent-hooks/agent-hook-installer.js \
        package/dist/server/terminal/agent-hooks/codex/codex.js \
        package/dist/server/terminal/agent-hooks/codex/codex-settings.js \
        package/dist/server/server/private-files.js \
    && printf '%s\n' '{"type":"module"}' > /terminal/stock-hooks/package.json \
    && chmod -R a-w /terminal/stock-hooks

# Remote orchestration commands use the published CLI and two server library entry points.
COPY workers/resident/paseo-cli/package*.json /paseo-cli-deps/
RUN npm ci --prefix /paseo-cli-deps --omit=dev --ignore-scripts --registry=https://registry.npmjs.org
RUN npm pack --registry=https://registry.npmjs.org @getpaseo/cli@0.18.2 \
    && echo '71fd8dc313ad42e4a421e19a8629ace31735d3adbefdfd6184c07fca8faad4a4d0b7d738d5a19ea2c46a570cabe1dcf49c2042584970d07760826804316ce18c  getpaseo-cli-0.18.2.tgz' | sha512sum -c - \
    && mkdir /paseo-cli \
    && tar -xzf getpaseo-cli-0.18.2.tgz --strip-components=1 -C /paseo-cli \
        package/LICENSE package/package.json package/bin/paseo package/dist \
    && mv /paseo-cli-deps/node_modules /paseo-cli/node_modules \
    && mkdir -p /paseo-cli/node_modules/@getpaseo/server \
    && tar -xzf getpaseo-server-0.18.2.tgz --strip-components=1 \
        -C /paseo-cli/node_modules/@getpaseo/server \
        package/package.json \
        package/dist/server/server/agent/agent-response-loop.js \
        package/dist/server/server/agent/structured-generation-providers.js \
        package/dist/server/server/agent/activity-curator.js \
        package/dist/server/server/agent/timeline-projection.js \
    && /paseo-cli/bin/paseo --version \
    && cd /paseo-cli \
    && node --input-type=module -e "await import('@getpaseo/server/agent-response'); await import('@getpaseo/server/agent-activity')"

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
COPY --from=terminal-builder /paseo-cli /opt/paseo-cli
RUN ln -s /opt/paseo-cli/bin/paseo /usr/local/bin/paseo
COPY workers/resident/supervisord-bridge.conf /etc/supervisor/resident/program.conf
COPY workers/resident/worker_bridge_supervision.py /usr/lib/python3/dist-packages/worker_bridge_supervision.py
CMD ["/usr/local/bin/resident-start"]
