# control-plane 生产镜像最小化对齐（#211）

- 状态：用户于 2026-10-03 批准按下述修订直接实施并提 PR；本地实施验证已完成，生产 rollout 未执行。
- 核验日期：2026-10-03。
- 代码基线：agent-platform `81e8989`（本次 fetch 后的 origin/main）。
- 静态消费者基线：infra-gitops `04ed64efd9caeca92a8e4c020c86faf3ff1d9040`。
- 范围：#211 的生产镜像边界、消费者证据、CI 输入与实现、验证及双仓交付方案；用户批准本单直接实施，不另开实施单。不发布镜像、不修改集群。

## 1. 当前消费者与代码链路

| 对象 | 已核验事实 | 证据与限制 |
| --- | --- | --- |
| GitOps 生产部署 | CP pin 为 `baseline-v2.19`；显式 `CONTROL_PLANE_RUNTIME_TRANSPORT=tcp`；没有 command/args 覆盖；UID/GID/fsGroup = 1000；`/data` 挂 PVC；Recreate；Git 未声明 replicas | infra-gitops `apps/prod/agents/control-plane.yaml`；本次重新读取，不以 CP 默认值推定 |
| 集群实际部署 | context `lorelum-core-01-admin` 下 `agents/control-plane` generation=9；镜像 tag、tcp、UID/GID/fsGroup、Recreate、探针与 Git 相符；实际 replicas=1 | 只读 `kubectl get deployment` 的定向字段查询；未读取 Secret 值 |
| 实际 CP Pod | `control-plane-77cd5457cb-tzs2f` Running、Ready=true、restartCount=0；镜像 digest `sha256:e76ad8169797484efd2363a70adad701fde008d929889cb34bbc4691150e6f35` | 只读 Pod 状态；仅证明旧镜像现态，不证明候选镜像通过验收 |
| 正常运维冒烟 | 经 CP Service 调 API，不启动生产镜像 stdio；健康/就绪为 `/healthz`、`/readyz` | `docs/acceptance/ops-runbook.md` 与 `deploy/baseline/README.md`；静态命令审阅，未执行生命周期操作 |
| 历史 host 回退 | 文档仍记载 scale CP 0 → 导出/收口 DB → `cp-env.sh` 启动宿主 CP → 恢复 manual Endpoints | `deploy/baseline/README.md` 的 #132 历史记录；保持原状，本次不修改宿主二进制，不新增或撤销历史 host 支持；不以调查这一路径阻塞镜像瘦身 |
| 仓库外 stdio 消费者 | 未确认 | 未发现不等于不存在；需维护者确认是否存在直接以生产 CP 镜像启动 stdio 的冒烟/回退/私有脚本 |

链路：

1. `internal/config/config.go`：源码默认 `stdio`；显式 `tcp` 才发现 in-cluster SA；tcp 缺 K8s、stdio 配 K8s 均拒启。
2. `cmd/control-plane/main.go`：tcp 装配 `runtime.Manager`、K8s TokenSource 与 registrar；本地 `runtime.New().Start(NodePath, AgentRuntimeEntry, ...)` 仅在 stdio 分支。
3. `internal/runtime/{runtime,manager,transport,protocol}.go`：本地 spawn 与 TCP 共享帧协议；连接、hello/版本兼容、重连诊断不是本次删除对象。
4. `deploy/baseline/Dockerfile.codex-worker`：worker 自己构建并携带 TS runtime、生产 node_modules、Node；不借用 CP 镜像内容。
5. `internal/http/server.go`：healthz 返回进程存活，readyz 检查 storage.Ping；**readyz 不代表 worker TCP/hello 已成功**，IPC 必须另验。
6. CA 分两类：K8s client 使用 SA 投影 CA（`internal/k8s/client.go`），logs reader 合并系统 CA 与配置 CA（`internal/k8s/logs.go`）；当前 CP 还有 HTTPS 上游 models 消费。#212 即使删除后者，也不构成直接删 CA 的依据。

## 2. 已批准的镜像与删除边界

采用网关线已有的 distroless static Debian 基础镜像及同一不可变 digest（实际构建已成功）；不引入新基础镜像评测或开发镜像，不声称该 pin 是最新版本。

- Go builder 保留 `CGO_ENABLED=0`（modernc SQLite），只产出 control-plane 二进制。
- runtime 采用 `gcr.io/distroless/static-debian12:nonroot` 的不可变 digest；保留系统 CA。
- **显式 `USER 1000:1000`**，不沿用 distroless 的默认 nonroot UID；否则会与现有 GitOps `runAsUser/runAsGroup/fsGroup:1000` 不一致。
- builder 创建 `/data`，COPY 时按 1000:1000 归属复制；无挂载可写目录与 PVC 实际挂载可写都要验证，不能只证明镜像内 chown。
- 保留 `/app` 工作目录、8080、`CONTROL_PLANE_LISTEN=:8080`、`CONTROL_PLANE_DB=/data/control-plane.db`；使用二进制绝对路径 ENTRYPOINT。
- 生产镜像设 `CONTROL_PLANE_RUNTIME_TRANSPORT=tcp`，与已核验的 GitOps env 一致；源码默认仍为 stdio。独立生产镜像未配置 K8s 时应拒启，不回退本地 Node。

| 项目 | 动作 | 保留边界 |
| --- | --- | --- |
| CP TS builder、npm ci、tsc | 删除 | worker TS builder 不变；CI TS typecheck/tests 不变 |
| CP Node runtime 基础镜像、Node/npm | 替换为静态 Go runtime | 仓库本地开发自备 Node，worker 自带 Node |
| CP `/app/agent-runtime`、dist、node_modules 的 COPY | 删除 | 不删 worker runtime，不删 stdio 基础代码 |
| CP `CONTROL_PLANE_NODE`、`CONTROL_PLANE_AGENT_RUNTIME` 镜像 ENV | 删除 | 源码配置字段与本地覆盖能力保留 |
| CP `COPY ipc/ ipc/` | 删除 | 无 Go package、生成/嵌入或运行时读取；不是镜像内容依赖。CI IPC 触发作为额外守卫保留，两者不混同 |
| CA、非 root、DB、监听/探针、SA/RBAC | 保留 | 瘦身不等于权限收紧；不改 API、IPC 或 SQLite 单写者纪律 |

开发路径：在源码 checkout 执行 `cd agent-runtime && npm ci && npm run build`，回仓库根配置本地 API token/DB 后运行 `go run ./cmd/control-plane`（不配置 K8s env）。不依赖生产 CP 镜像、不增加 dev 镜像、不重建会话治理。若已有生产镜像 stdio 消费者，先迁往此路径或另行对齐，不带着未知消费者直接删依赖。

## 3. CI 输入与触发矩阵

现状 `.github/workflows/ci.yml`：CP 对 agent-runtime/IPC 均触发；worker 对 agent-runtime 触发、对 IPC schema 单独变更不触发；verify 总是执行 Go 与 TS 验证。

已移除 CP 过滤器的 `agent-runtime/**`，保留 `ipc/**` 额外守卫。增加 `deploy/platform/*_test.go` 触发与既有 image-build job 内的镜像冒烟；CP no-push 构建 `load: true` 后执行测试。不增 job、不改 ready/draft 门控或 `some-with-excludes` 语义。

| 变更 | CP 镜像 | worker 镜像 | 理由 |
| --- | --- | --- | --- |
| go.mod/go.sum、CP cmd/internal（既有 gateway 排除不变） | 构建 | 不单独构建 | Go 二进制与 embedded worker templates/defaults 是 CP 的真实输入 |
| agent-runtime 源码/package/lock/tsconfig | 不构建 | 构建 | TS 不再进入 CP；继续进入 worker |
| ipc/** | 保留构建守卫 | 保持当前不单独触发 | 额外契约守卫，不是镜像内容依赖：schema 当前不生成/嵌入二进制，也不进入 worker；实际两侧行为修改须同时提交对应 Go/TS 代码并触发各自构建 |
| CP Dockerfile/镜像验收测试 | 构建 | 不单独构建 | CP 镜像输入 |
| worker Dockerfile/supervisord/worker-package* | 不构建 | 构建 | worker 镜像输入 |
| CI workflow | 构建 | 构建 | 保持既有 CI 输入守卫；网关守卫也不变 |
| 网关源码/Dockerfile、web/OpenAPI 生成物 | 按既有过滤器不联动 | 按既有过滤器不联动 | 不扩大此次范围；网关按自己的过滤器构建 |

已使用真实 workflow YAML 与 picomatch，按 `some-with-excludes` 语义验证 20 个正反样例（包括 TS-only、Go-only、IPC-only、worker-only、gateway-only、workflow），不是仅 grep YAML。#208/#209 尚 OPEN、无对齐评论；实施前重新检查 retained runtime 与输入依赖，不能预删会话/idle/诊断路径。

## 4. 后续实施验证与交付

1. 静态与回归：`go build ./cmd/...`、`go vet ./...`、`go test ./...`（CI 再跑 race）；agent-runtime typecheck/tests；验证源码 stdio 默认与 TCP fail-closed 未变。
2. 镜像：只做本地/CI no-push 构建。审阅最终 rootfs 与镜像 config，证明无 Node/npm/runtime/dist/node_modules、本地入口 ENV，USER=1000:1000、CA 存在。distroless 无 shell，不用 `docker exec sh` 作为验收方案。
3. DB 权限：无挂载启动条件下检查 `/data` 元数据；另在正确 fsGroup 的临时挂载场景实际创建 SQLite/WAL/SHM、重启恢复。镜像内归属不替代 PVC 验证。
4. TCP 与探针：离线测试 Go manager/真实 TCP fake peer 的 hello、版本、通道恢复；批准的集群窗口再验证新镜像启动、healthz/readyz、worker 连接/IPC 诊断与 catalog 热载、重启恢复。仅 readyz 成功不能代替这些验证。
5. stdio：源码 checkout 的本地 Node + runtime build 做基础启动/hello 回归，不用生产镜像；不扩展会话治理。
6. 发布：本仓实施 PR 只改代码/镜像/CI/相关说明，不预引 manifest tag；merge → main CI 绿 → 未占用 baseline tag → CI release-retag → infra-gitops bump PR → Flux Recreate rollout。worker env tag 是否随共享发布前进，按既有双仓 SOP 执行；不手动 publish/docker push。
7. 回退：同一代码基线的镜像瘦身本身不迁移 DB。经 infra-gitops revert/bump 回已验证的旧 CP tag，维持 Recreate 与单写者，不切 host、不删 PVC。若同时发布 #208/#209 的 schema 变化，另验证旧二进制读取新库的兼容性，不能套用“镜像可退即 DB 可退”。历史 host 路径保持原状，本次不新增或撤销其支持，不作为实施门槛。

实际实施文件：`deploy/platform/Dockerfile.control-plane`、`.github/workflows/ci.yml`、`README.md`（部署说明）、`deploy/baseline/README.md`（开发/回退澄清）、`deploy/platform/image_test.go` 和本记录。若需要跨库修正文档或 manifest，另走 infra-gitops PR，本轮不改其内容。

ADR 判定：建议引用 ADR 0005（部署不依赖本地 Node、开发 stdio 保留）、0008（集群常驻/单写者/SA）与 0016（双仓静态所有权/发布）。按此方案不改变拓扑/契约/权限，不新增或 supersede ADR。ADR 0008 的历史 host 回退保持原状，本单不改变支持边界。infra-gitops agents README 及 ADR 0016 原文仍有“预引 next tag”的旧措辞，与当前 AGENTS.md 和 baseline README 冲突；此处采用明确的现行 SOP“不预引”，跨库文字澄清作为后续动作，不改写历史 ADR。

## 5. 实施验证与剩余验收

| 验证 | 本轮结果 |
| --- | --- |
| Docker 本地 no-push 构建 | PASS，镜像 `agent-platform/control-plane:issue-211`；固定基础镜像可拉取并运行 |
| `CONTROL_PLANE_TEST_IMAGE=agent-platform/control-plane:issue-211 go test -v ./deploy/platform -run TestControlPlaneImage -count=1` | PASS：最终 rootfs、静态 ELF、UID/GID、入口/ENV、可解析 CA、无 Node/runtime；无挂载和 named volume 两场景 SQLite/WAL/SHM 归属 1000，启动探针、重启恢复及 `PRAGMA integrity_check` 均通过 |
| `go build ./cmd/...` / `go vet ./...` / `go test ./...` | PASS；先构建 agent-runtime/dist，避免 stdio 测试因未构建而跳过 |
| Linux 容器 `go test -race ./...` | PASS；Windows 现有 MinGW/DLL 环境执行 race binary 报 `0xc0000139`，未作为代码结论，改在 golang:1.26-alpine + gcc/musl/Node 的只读源码挂载中验证 |
| web `npm run gen:api` / 生成物 diff / `npm run build` | PASS，无契约生成物漂移 |
| agent-runtime `npm ci` / build / typecheck / test | PASS；53 项测试无 skip，含 TCP hello/鉴权/版本/单连接/轮换与 stdio 保留能力 |
| CI 输入矩阵 | PASS：真实 YAML + picomatch 验证 20 个正反例，TS-only 不构建 CP、仍构建 worker；IPC-only 保留 CP 额外守卫 |
| 密钥扫描与 diff 格式 | PASS；测试凭据每次随机生成，通过环境传递，不入库、不输出 |
| 新镜像生产 rollout/PVC/真实 worker 连接 | 未执行，不把本地 named volume 或 probe 冒烟当作集群/worker IPC 验收；Go TCP manager/传输真实 socket 测试与 TS IPC 测试已回归 |

本地镜像冒烟在隔离容器中运行，K8s URL 指向容器自身未监听的 loopback 端口，不访问生产集群，不供给 worker。readyz 仅证明 SQLite 可用；TCP hello/连接恢复由 `internal/runtime` 与 TS IPC 的独立测试证明，生产 IPC 回归仍按批准的发布窗口执行。

剩余消费者确认只有一项：是否存在必须继续用生产 CP 镜像运行 stdio 的外部脚本。已在当前任务向用户提问；未得到答复前，PR 保留待确认项，不断言不存在，也不因此无限挂起代码修改。若存在，先迁往源码开发路径或重新对齐再合并。历史 host 回退不属于此门槛。

用户明确批准直接实现并提 PR，因此本次不另开实施单；PR 关联 #211，合并前必须完成 stdio 消费者确认；当前不宣称 issue 的完整验收已完成。不执行镜像发布或集群变更。Docker 初始不可用，已恢复并完成上述本地验收。

复核结论：按 ap-ai-code-review 八维检查本次 Dockerfile/CI/测试/文档，无未处理 must-fix；未改 Go/TS 业务逻辑、HTTP/IPC schema、DB schema、SA/RBAC 或静态面 manifest。ADR 0005/0008/0016 已覆盖本次边界，不新增 ADR。新增验证用例为可选 Docker 集成测试，普通 Go 验证不依赖 Docker；CI 将其放在原 image-build job，测试容器/volume 按创建 ID/随机名字清理。
