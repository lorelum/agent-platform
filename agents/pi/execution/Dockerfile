# syntax=docker/dockerfile:1
# Pi 运行时镜像（ADR 0020 决策 3，#242）：init 容器把 /rt 复制进 emptyDir，任务容器只读挂载后执行。
# 自包含：Node 24（含 libstdc++/libgcc_s，rpath=$ORIGIN/../lib）+ Pi（锁定版本）+ wrapper。
# glibc 基线，linux/amd64；musl 任务镜像不支持。build context = agents/pi/execution。
FROM node:24.21.0-bookworm-slim@sha256:d6aa754f16b3197301076f047b5def2f02ea1dbbc2ca920407d46d7ec7f87b20 AS build
RUN apt-get update \
    && apt-get install -y --no-install-recommends patchelf \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /rt/pi
COPY package.json package-lock.json ./
# --ignore-scripts：与 Pi 官方容器化文档一致；npm 缓存在 /root/.npm，不进 /rt
ARG NPM_REGISTRY=https://registry.npmjs.org
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund --registry=${NPM_REGISTRY}
RUN mkdir -p /rt/bin /rt/lib /rt/wrapper \
    && cp /usr/local/bin/node /rt/bin/node \
    && cp -L /lib/x86_64-linux-gnu/libstdc++.so.6 /lib/x86_64-linux-gnu/libgcc_s.so.1 /rt/lib/ \
    && patchelf --set-rpath '$ORIGIN/../lib' /rt/bin/node \
    && /rt/bin/node --version
COPY launcher/pi launcher/ap-run /rt/bin/
COPY wrapper/wrapper.mjs /rt/wrapper/wrapper.mjs
COPY --chmod=0444 licenses/pi/LICENSE /rt/pi/licenses/pi/LICENSE
RUN chmod 0555 /rt/bin/pi /rt/bin/ap-run /rt/pi/licenses /rt/pi/licenses/pi

# busybox 只提供 init 容器用的 cp；glibc 变体与 /rt 无关，/rt 不依赖它。
FROM busybox:1.37-glibc@sha256:42a9ff19af33811ee466b24c66384461d37c32dcc28d1d27d49b8aca816bd5ee
COPY --from=build /rt /rt
USER 65532:65532
# init 容器命令：cp -R /rt/. <emptyDir>/（-R 保留符号链接与权限位；非 root 无法保留属主，故不用 -a）
ENTRYPOINT ["cp", "-R", "/rt/.", "/rt-out/"]
