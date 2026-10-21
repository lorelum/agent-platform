# Fixed native program assets; build context is the repository root.
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe
COPY agents/codex/resident/worker-package.json /opt/agent-assets/codex/package.json
COPY agents/codex/resident/worker-package-lock.json /opt/agent-assets/codex/package-lock.json
RUN npm ci --prefix /opt/agent-assets/codex --omit=dev --registry=https://registry.npmmirror.com
COPY --chmod=755 agents/codex/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
