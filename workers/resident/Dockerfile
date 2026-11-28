# syntax=docker/dockerfile:1
# Shared resident base: system tools, Paseo and operations runtime; no agent programs.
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
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS resident-core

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

COPY workers/resident/supervisord.conf /etc/supervisor/supervisord.conf
COPY --chmod=755 workers/resident/resident-paseo /usr/local/bin/resident-paseo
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

CMD ["/usr/local/bin/resident-start"]

FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS paseo-source
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git g++ make python3 \
    && rm -rf /var/lib/apt/lists/*
COPY workers/resident/paseo-source.lock workers/resident/build-paseo-source.sh /build/
RUN --mount=type=cache,target=/root/.npm bash /build/build-paseo-source.sh /build/paseo-source.lock /opt/paseo

FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS paseo-central
COPY --link --from=paseo-source /opt/paseo /opt/paseo
COPY workers/resident/remote/authority.ts workers/resident/remote/central.ts workers/resident/remote/maintenance.ts workers/resident/remote/run-central.ts /opt/paseo/ap/
ENTRYPOINT ["node", "/opt/paseo/ap/run-central.ts"]

FROM resident-core AS paseo-resident
COPY --link --from=paseo-source /opt/paseo /opt/paseo
COPY workers/resident/remote/resident.ts /opt/paseo/ap/
ENV PATH="/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:/opt/paseo/node_modules/.bin:${PATH}"

FROM resident-core AS resident-worker
# 依赖按 lockfile 全图安装（可复现）；bin 经 PATH 供 supervisord 裸命令解析。
COPY workers/resident/package.json /opt/worker-deps/package.json
COPY workers/resident/package-lock.json /opt/worker-deps/package-lock.json
RUN npm ci --prefix /opt/worker-deps --omit=dev --registry=https://registry.npmmirror.com
ENV PATH="/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:/opt/worker-deps/node_modules/.bin:${PATH}"
