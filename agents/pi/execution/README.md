# Pi 运行时镜像（ADR 0020）

自包含的 Node 24 + Pi（版本锁定见本目录 `package.json`，当前 `1.5.0`）+ wrapper。Kubernetes 准入和执行通过只读镜像卷挂载其中的 `rt` 到 `/rt`。**不构建合并镜像，不含任务工具链。**

## 镜像内容

```
/rt/bin/node        官方 Node 24.21.0 二进制，rpath=$ORIGIN/../lib（不依赖任务镜像的 libstdc++）
/rt/lib/            libstdc++.so.6 / libgcc_s.so.1
/rt/bin/pi          `pi` 入口（准入探针：pi --version）
/rt/bin/ap-run      任务容器入口：exec node wrapper.mjs "$@"
/rt/pi/node_modules @earendil-works/pi-coding-agent（package-lock.json 锁定，当前 1.5.0，--omit=dev --ignore-scripts）
/rt/wrapper/wrapper.mjs
```

- 基线：linux/amd64 + glibc。musl 任务镜像无法启动（见下「失败可区分」）。Node 官方二进制 + 捆绑的 libstdc++ 只依赖任务镜像的 glibc 基础库；首版仅在 Debian bookworm（glibc 2.36）Node 22 镜像上验证，不承诺更老的 glibc。
- 外层基础镜像 busybox:glibc 为执行 init 容器提供目录准备命令。`/rt` 不依赖它。
- 镜像默认入口 `cp -R /rt/. /rt-out/` 用于旧控制面和 Docker 冒烟。非 root 可运行，目标卷需可写。`-R` 保留符号链接与权限位。

## wrapper 契约

只做四件事：生成指向网关执行入口的 Pi 模型配置；把依赖映射复制进 workspace；以 `--print --mode json` 启动 Pi；日志落盘并记录退出码。**不解包、不校验输入**（由 `internal/controlplane/execution/pod` 的 `inputs` 容器负责）。

调用：`ap-run --prompt-file <file> [--session <id>] [--append-system-prompt <file>] [--skill <path>]... [--extension <path>]... [--thinking <level>] [--tools <list>]`。白名单之外的参数一律拒绝（exit 64），不透传给 Pi。

环境变量：

| 变量 | 必需 | 说明 |
| --- | --- | --- |
| `AP_GATEWAY_BASE_URL` / `AP_GATEWAY_API` / `AP_MODEL_ID` | 是 | 网关执行入口、协议（`openai-completions`/`openai-responses`/`anthropic-messages`）、模型 |
| `AP_EXEC_TOKEN` | 是 | 执行令牌；models.json 只写 `$AP_EXEC_TOKEN` 引用，值不落盘 |
| `AP_DEP_MAP` | 否 | JSON：`[{"from":"/abs/image/path","to":"workspace/relative/path"}]`；复制（不链接），目标已存在或越出 workspace 则失败 |

固定挂载点 `/workspace` `/session` `/logs` `/scratch`（ADR 0020 决策 5，不可配置；`AP_ROOT` 仅供测试整体平移）。

- HOME、`PI_CODING_AGENT_DIR`、`TMPDIR` 分别为 `/scratch/{home,pi-agent,tmp}`，不在任何产物目录内。Pod 另需把 `/tmp` 挂成 emptyDir（只读根文件系统，由 CP Kubernetes 适配器渲染）。
- Pi 以 `PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1 PI_TELEMETRY=0` 启动，`--session-dir /session`，cwd 为 `/workspace`。
- 日志：`/logs/pi.stdout.jsonl`（JSON 事件流）、`pi.stderr.log`。
- 退出记录 `/logs/wrapper-exit.json`：`{"source":"wrapper","phase":"usage|setup|pi","exitCode":N,"signal":null}`。Pi 退出码透传；64 = 调用/配置错误，70 = Pi 启动前的准备失败，71 = 退出记录写入失败；Pi 被信号终止时 `exitCode` 为 null、wrapper 退出 128+n。该记录只是补充，终止事实以 kubelet 上报的容器状态为准（ADR 0020 决策 5）。

### 失败可区分

wrapper 尽力写入 `wrapper-exit.json`，但写入失败（退出 71）、wrapper 被 SIGKILL 或 OOM 终止时，可能没有有效记录。运行时本身无法启动（如 musl：`/rt/bin/node: not found`，shell 退出 127）也不会产生记录。**记录缺失只表示 wrapper 结果未知**，不能单独证明运行时未启动；须结合 kubelet 状态与日志判断。准入拒绝逻辑归 `internal/controlplane/execution/environment`。

## 测试

- `npm ci --ignore-scripts && npm test`：锁文件指定的真实 Pi 对 `test/mock-model.mjs`（模拟 OpenAI 兼容端点，不调用真实模型）；仅 Linux。CI 在 `verify` job 中、仅 `agents/pi/execution/**` 变更时运行。
- `docker build -t ap-pi-runtime:dev .`（本目录为上下文），然后 `RUNTIME_IMAGE=ap-pi-runtime:dev node test/image-smoke.mjs`：需 docker。把运行时注入 Node 22 / glibc 任务镜像，在非 root、drop ALL、no-new-privileges、只读根文件系统下跑 Pi 工具调用与 `--session` 恢复，并检查 musl 失败形态。CI 在 `image-build` job 运行；脚本创建的容器/卷/网络带 `apsmoke=<APSMOKE_RUN>` label，CI 末尾只清理本次 run 的残留。

## 发布

遵循 ADR 0016：本仓发布 PR 不预引 tag → merge → main CI 构建并推 `pi-runtime:main` / `sha-<short>` → `git tag baseline-vX.Y` → release-retag 零重建复制为同名 tag。镜像引用以 tag 或 digest 固定，tag 不可复用。升级 Pi = 改 `package.json`/`package-lock.json` 并发布新镜像；升级后须对（环境，运行时）组合重新准入（ADR 0020 决策 3）。不手动 `docker push`。注意：对未改动本目录的提交，`push-ghcr` 走 alias 分支，依赖 `pi-runtime:main` 已存在（首次随本目录合入时由构建分支产生）；缺失时显式失败，不静默重建。
