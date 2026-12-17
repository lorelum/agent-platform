ARG RESIDENT_IMAGE
# Match workers/resident/Dockerfile's Node/glibc base for native npm addons.
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS paseo-deps
ARG NPM_REGISTRY=https://registry.npmjs.org
COPY package*.json /opt/worker-deps/
RUN npm ci --prefix /opt/worker-deps --omit=dev --registry=${NPM_REGISTRY}

FROM ${RESIDENT_IMAGE}

# Offline protocol oracle; this derived image is never published.
RUN mv /usr/local/bin/resident-start /usr/local/bin/bridge-resident-start
COPY supervisord-paseo.conf /etc/supervisor/resident/program.conf
COPY --chmod=755 resident-start /usr/local/bin/resident-start
# Reuse the installed tree across resident rebuilds without exporting npm's download cache.
COPY --link=true --from=paseo-deps /opt/worker-deps/ /opt/worker-deps/
ENV PATH="/opt/worker-deps/node_modules/.bin:${PATH}"
ENV PASEO_WORKER_URL=ws://127.0.0.1:6767/ws
ENV PASEO_WORKER_HOST=127.0.0.1:6767
ENV PASEO_WORKER_TLS_SERVER_NAME=localhost
