# syntax=docker/dockerfile:1
ARG RESIDENT_IMAGE
ARG OMP_ASSETS_IMAGE
FROM ${OMP_ASSETS_IMAGE} AS omp
FROM ${RESIDENT_IMAGE}

# The SDK lives outside /opt/agents/omp, the native provider detection path.
COPY --from=omp /opt/agent-assets/omp/bin/bun /opt/cluster-ops/bin/bun
COPY --from=omp /opt/agent-assets/omp/node_modules /opt/cluster-ops/agents/omp/resident/node_modules
RUN rm /opt/cluster-ops/agents/omp/resident/node_modules/.bin/omp
RUN curl -fsSL https://dl.k8s.io/release/v1.35.6/bin/linux/amd64/kubectl -o /usr/local/bin/kubectl \
    && echo '5d11e2ba01ea68ffd053f56e27738e2b4330013ee67f7e46c6da6c585d3c9926  /usr/local/bin/kubectl' | sha256sum -c - \
    && chmod 0755 /usr/local/bin/kubectl
COPY agents/cluster-ops/resident/src/ /opt/cluster-ops/agents/cluster-ops/resident/src/
COPY --chmod=755 agents/cluster-ops/resident/cluster-ops /usr/local/bin/cluster-ops
COPY agents/cluster-ops/resident/paseo-config.json /etc/cluster-ops/paseo-config.json
COPY --chmod=755 agents/cluster-ops/resident/start /usr/local/bin/cluster-ops-start
ENV PASEO_HOME=/var/lib/cluster-ops/paseo CLUSTER_OPS_WORKSPACE_ROOT=/workspace
CMD ["/usr/local/bin/cluster-ops-start"]
