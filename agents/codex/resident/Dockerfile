# Fixed native program assets; build context is the repository root.
FROM node:25-trixie-slim@sha256:aabbe39553d15ede8a97cc60c9e1a97034ff772afcf696ea42b94e7f5f2ec71b
COPY agents/codex/resident/package.json /opt/agent-assets/codex/package.json
COPY agents/codex/resident/package-lock.json /opt/agent-assets/codex/package-lock.json
RUN npm ci --prefix /opt/agent-assets/codex --omit=dev --registry=https://registry.npmmirror.com
COPY --chmod=755 agents/codex/resident/export-agent-assets /usr/local/bin/export-agent-assets
ENTRYPOINT ["/usr/local/bin/export-agent-assets"]
