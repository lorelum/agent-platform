# Fixed OMP assets; build context is the repository root.
FROM oven/bun:1.4.5@sha256:3aa040e5445efa09d75bb428a64ba50db13e2b3ac9b6b0c7f145615f62b2ee18 AS bun
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS builder
COPY agents/omp/resident/package.json /opt/agent-assets/omp/package.json
COPY agents/omp/resident/package-lock.json /opt/agent-assets/omp/package-lock.json
RUN npm ci --prefix /opt/agent-assets/omp --omit=dev --registry=https://registry.npmmirror.com \
    && mkdir -p /opt/agent-assets/omp/bin
COPY agents/omp/resident/adapt-mcp.mjs agents/omp/resident/adapt-prompt.mjs /tmp/
RUN node /tmp/adapt-mcp.mjs /opt/agent-assets/omp && node /tmp/adapt-prompt.mjs /opt/agent-assets/omp \
    && rm /tmp/adapt-mcp.mjs /tmp/adapt-prompt.mjs
COPY --from=bun /usr/local/bin/bun /opt/agent-assets/omp/bin/bun
# Use the shipped Bun source entry so CLI and Paseo SDK share the literal adapter.
RUN chmod +x /opt/agent-assets/omp/node_modules/@oh-my-pi/pi-coding-agent/src/cli.ts \
    && ln -s ../node_modules/@oh-my-pi/pi-coding-agent/src/cli.ts /opt/agent-assets/omp/bin/omp
# The ordinary Worker mounts only /opt/agent-assets/omp as its program volume.
COPY agents/omp/resident/runner/lsp-server/package*.json /opt/agent-assets/omp-custom/runner/lsp-server/
RUN npm ci --prefix /opt/agent-assets/omp-custom/runner/lsp-server --omit=dev --ignore-scripts --registry=https://registry.npmmirror.com
COPY --chmod=0444 agents/omp/resident/runner/run.ts agents/omp/resident/runner/save-report-v1 agents/omp/resident/runner/run-commands-v1 agents/omp/resident/runner/run-commands-v2 /opt/agent-assets/omp-custom/runner/
COPY --chmod=0444 agents/omp/resident/runner/thinking-level-v1 agents/omp/resident/runner/native-tool-worker-v1 agents/omp/resident/runner/native-tools.ts /opt/agent-assets/omp-custom/runner/
COPY --chmod=0444 agents/omp/resident/runner/native-lsp.ts agents/omp/resident/runner/native-web-search.ts /opt/agent-assets/omp-custom/runner/
COPY --chmod=0444 internal/workercontract/customruntime/custom-runtime.json /opt/agent-assets/omp-custom/runner/custom-runtime.json
COPY --chmod=0444 agents/omp/resident/runner/tools/save-report.ts /opt/agent-assets/omp-custom/runner/tools/
COPY agents/omp/resident/runner/skills/ /opt/agent-assets/omp-custom/runner/skills/
# COPY sets asset file modes; directories also need execute permission for non-root readers.
RUN chmod 0555 /opt/agent-assets/omp-custom/runner /opt/agent-assets/omp-custom/runner/tools \
    && chmod -R a+rX,a-w /opt/agent-assets/omp-custom/runner/skills

# Share the pinned resident-worker Node base layers while discarding builder npm cache
# and intermediate overlay copies; keep omp and omp-custom in separate layers for cache reuse.
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe
COPY --from=builder /opt/agent-assets/omp /opt/agent-assets/omp
COPY --from=builder /opt/agent-assets/omp-custom /opt/agent-assets/omp-custom
COPY --chmod=755 agents/omp/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
