# Fixed OMP assets; build context is the repository root.
FROM oven/bun:1.4.4@sha256:1d22548f177f4ff38e0c15baa3c2c46c6c2060ba2d1bc573bb4720b407548f1d AS bun
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS custom-agent
# Paseo bundles the absolute Bun entry. Build at the same path the daemon sees.
WORKDIR /opt/agents/omp/custom-agent
COPY agents/omp/custom-agent/package*.json ./
COPY agents/omp/custom-agent/runtime/prepare.mjs ./runtime/
RUN npm ci --omit=dev --no-audit --no-fund --registry=https://registry.npmmirror.com
COPY agents/omp/custom-agent/ ./

FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe
COPY agents/omp/resident/package.json /opt/agent-assets/omp/package.json
COPY agents/omp/resident/package-lock.json /opt/agent-assets/omp/package-lock.json
RUN npm ci --prefix /opt/agent-assets/omp --omit=dev --registry=https://registry.npmmirror.com \
    && mkdir -p /opt/agent-assets/omp/bin
COPY agents/omp/resident/adapt-mcp.mjs /tmp/adapt-mcp.mjs
RUN node /tmp/adapt-mcp.mjs /opt/agent-assets/omp && rm /tmp/adapt-mcp.mjs
COPY --from=bun /usr/local/bin/bun /opt/agent-assets/omp/bin/bun
# Use the shipped Bun source entry so CLI and Paseo SDK share the literal adapter.
RUN chmod +x /opt/agent-assets/omp/node_modules/@oh-my-pi/pi-coding-agent/src/cli.ts \
    && ln -s ../node_modules/@oh-my-pi/pi-coding-agent/src/cli.ts /opt/agent-assets/omp/bin/omp
COPY --chmod=0444 agents/omp/resident/runner/run.ts agents/omp/resident/runner/save-report-v1 /opt/agent-assets/omp/runner/
COPY --chmod=0444 agents/omp/resident/runner/tools/save-report.ts /opt/agent-assets/omp/runner/tools/
COPY --from=custom-agent /opt/agents/omp/custom-agent /opt/agent-assets/omp/custom-agent
COPY --chmod=755 agents/omp/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
