# Fixed native OMP assets; build context is the repository root.
FROM oven/bun:1.4.2@sha256:9114c058aeae42162ee16dd5084b95fe9473970bb6bcb5b232ab1630f0546895 AS bun
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe
COPY agents/omp/resident/worker-package.json /opt/agent-assets/omp/package.json
COPY agents/omp/resident/worker-package-lock.json /opt/agent-assets/omp/package-lock.json
RUN npm ci --prefix /opt/agent-assets/omp --omit=dev --registry=https://registry.npmmirror.com \
    && mkdir -p /opt/agent-assets/omp/bin
COPY --from=bun /usr/local/bin/bun /opt/agent-assets/omp/bin/bun
RUN ln -s ../node_modules/@oh-my-pi/pi-coding-agent/dist/cli.js /opt/agent-assets/omp/bin/omp
COPY --chmod=755 agents/omp/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
