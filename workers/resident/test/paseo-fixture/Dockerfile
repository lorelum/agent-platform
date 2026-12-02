ARG RESIDENT_IMAGE
FROM ${RESIDENT_IMAGE}

# Offline protocol oracle; this derived image is never published.
COPY workers/resident/test/paseo-fixture/package*.json /opt/worker-deps/
RUN npm ci --prefix /opt/worker-deps --omit=dev --registry=https://registry.npmmirror.com \
    && mv /usr/local/bin/resident-start /usr/local/bin/bridge-resident-start
COPY workers/resident/test/paseo-fixture/supervisord-paseo.conf /etc/supervisor/resident/program.conf
COPY --chmod=755 workers/resident/test/paseo-fixture/resident-start /usr/local/bin/resident-start
ENV PATH="/opt/worker-deps/node_modules/.bin:${PATH}"
ENV PASEO_WORKER_URL=ws://127.0.0.1:6767/ws
ENV PASEO_WORKER_HOST=127.0.0.1:6767
ENV PASEO_WORKER_TLS_SERVER_NAME=localhost
