# Fixed native program assets; build context is the repository root.
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS builder
ARG NPM_REGISTRY=https://registry.npmjs.org
COPY agents/codex/resident/package.json /opt/agent-assets/codex/package.json
COPY agents/codex/resident/package-lock.json /opt/agent-assets/codex/package-lock.json
RUN npm ci --prefix /opt/agent-assets/codex --omit=dev --registry=${NPM_REGISTRY}

# Share the pinned resident-worker Node base layers while discarding builder npm cache.
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe
COPY --from=builder /opt/agent-assets/codex /opt/agent-assets/codex
COPY --chmod=0444 agents/codex/resident/licenses/codex/LICENSE /opt/agent-assets/codex/licenses/codex/LICENSE
COPY --chmod=0444 agents/codex/resident/licenses/codex/NOTICE /opt/agent-assets/codex/licenses/codex/NOTICE
RUN chmod 0555 /opt/agent-assets/codex/licenses /opt/agent-assets/codex/licenses/codex
COPY --chmod=0555 agents/codex/resident/init-resident.sh /opt/agent-assets/codex/init-resident.sh
COPY --chmod=755 agents/codex/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
