# ============================================================
# codex-worker 镜像 —— supervisord 托管双实例（happy 退役 #56）
#   实例A: codex app-server --listen ws://0.0.0.0:4500（电脑/平台 ws 通道）
#   实例B: paseo daemon（手机 paseo 通道，方案 A，见 supervisord.conf）
# 版本全 pin（AP-08 修复项「版本 pin」）：
#   基础镜像 digest pin；codex/paseo 依赖图真源 =
#   worker-package.json + worker-package-lock.json（npm ci 全图
#   精确安装，传递依赖不漂移；版本变更改 package 后重生成 lock）
# ============================================================
# --- builder: agent-runtime（TS dist + 生产依赖，#92；构建上下文 = 仓库根）---
# npm 源走 npmmirror（#150 自托管 runner 实测：ap-ci-1 上本镜像构建 10m37s，
# 大头是 npmjs 国际链路下载）。lockfile 的 integrity 字段由 npm ci 逐包校验，
# 换源只改下载通道、不改安装内容（镜像 bytes 不受影响）。
# Debian 13；builder/runtime 使用同一基础镜像，避免发行版漂移。
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe AS ts-builder
WORKDIR /src
COPY agents/codex/ops-runtime/package.json agents/codex/ops-runtime/package-lock.json ./agent-runtime/
RUN cd agent-runtime && npm ci --registry=https://registry.npmmirror.com
COPY agents/codex/ops-runtime/tsconfig.json agent-runtime/
COPY agents/codex/ops-runtime/src/ agent-runtime/src/
RUN cd agent-runtime && npx tsc && npm ci --omit=dev --registry=https://registry.npmmirror.com

# --- runtime ---
FROM node:24-trixie-slim@sha256:8ec5d7557396cfe32d21c3f9c13072355ceab22b584578ca4bb28af31120cffe

# 构建时验证发行版；由 CI image-build 执行，不依赖宿主机系统版本。
RUN . /etc/os-release && test "$VERSION_ID" = 13 && test "$VERSION_CODENAME" = trixie \
    && node -e 'if (process.versions.node.split(".")[0] !== "24") process.exit(1)'

# 基本工具 + supervisord（进程托管）+ bubblewrap（codex 沙箱依赖，AP-03 §5）
#   psmisc: fuser —— app-server 重启前按端口清场（孤儿进程继承监听 FD 问题，B1 实测）
#   procps: ps —— paseo daemon 进程注册表 reconcile 依赖（spike 实测：无 ps → spawn ps ENOENT crash，#32）
#   lbzip2 —— paseo 本地语音模型包 .tar.bz2 解压（#92 live 实测缺包 → Model download failed）
RUN apt-get update && apt-get install -y --no-install-recommends \
      git curl ca-certificates python3 supervisor bubblewrap psmisc procps lbzip2 \
    && rm -rf /var/lib/apt/lists/*

# 依赖按 lockfile 全图安装（可复现）；bin 经 PATH 供 supervisord 裸命令解析。
# 注意：npm ci 只认标准文件名，COPY 时重命名（仓库名保持 worker-* 前缀防歧义）
COPY agents/codex/worker-package.json /opt/worker-deps/package.json
COPY agents/codex/worker-package-lock.json /opt/worker-deps/package-lock.json
RUN npm ci --prefix /opt/worker-deps --omit=dev --registry=https://registry.npmmirror.com
ENV PATH="/opt/worker-deps/node_modules/.bin:${PATH}"

COPY agents/codex/supervisord.conf /etc/supervisor/supervisord.conf
# agent-runtime（会话面 TCP 形态，ADR 0002 选项 A）
COPY --from=ts-builder /src/agent-runtime/dist /opt/agent-runtime/dist
COPY --from=ts-builder /src/agent-runtime/node_modules /opt/agent-runtime/node_modules

WORKDIR /workspace

CMD ["supervisord", "-n", "-c", "/etc/supervisor/supervisord.conf"]
