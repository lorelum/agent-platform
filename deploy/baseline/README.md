# Codex Worker + Paseo 基线（RKE2 core-01 部署基线；k3s 线历史见 git 与 ADR）

> 已验证并固化的部署基线。**worker 供给面已退役（#110，2026-09）**；**静态面（含网关线）已全部移库 infra-gitops `apps/prod/agents/` 并由 Flux 接管（ADR 0016，infra-gitops PR #9 / #10，2026-09-26/27）——ns/CP/router/paseo ingress/网关的 manifest 与部署职责不在本目录**。现存内容 = 密钥脚本、模板、基线配置参照与验证脚本；Codex 镜像资产已迁到 `agents/codex/`，网关 Dockerfile 位于 `deploy/platform/`。
> 改动需走 PR 并在验证计划内回归。
> happy 已退役（#56，2026-09-07）；手机通道 = paseo。

## 架构

```text
手机 Paseo App（浏览器 web app，经集群既有内网代理链路）
                  ──► ctr-<hex12>.agent.internal.lorelum.com（集群私有域）
                      ↓
                 CoreDNS rewrite（*.internal.lorelum.com → 私有 Traefik，集群设施）
                      ↓
                 私有 Traefik websecureinternal（TLS 终止；IngressRoute 通配，ADR 0015）
                      ↓
                 worker-router:8091（control-plane vhost 按 Host 分发，#127 核心延用）
                      ↓
                 <cid>.agents.svc:6767（kube-dns 实时解析，零路由状态）
                                                   │ supervisord 双实例（happy 退役 #56）:
                                                   │   A: codex app-server --listen ws://0.0.0.0:4500
                                                   │   B: paseo daemon（--listen 0.0.0.0:6767，#32）
                                                   └──► gateway:8080（Go 网关 v2：白名单/SSE 透传/
                                                        Bearer 注入 + Secret watch 热载）
                                                            └──► new-api 中转站 /v1/responses ──► 上游模型
```

> worker 拓扑现状（供给面退役 #110 后仍成立——控制面供给的镜像与对象同构）：
> 集群内的 worker Deployment/Service/PVC 由控制面按期望态管理（adopt 纳管存量 +
> 新建全走控制面），本目录只保留其**镜像构建线**与拓扑事实描述。

> worker 的模型流量自 PR②（#22）起经网关（`http://gateway:8080/v1`）：
> pod 内零真实密钥、零上游地址；上游配置在 `llm-gateway-secrets`（集群直管，
> live patch 轮换经 watch 热载零重启），上游换血对全部 worker 透明。
> 网关现为 Go 自研 v2（ADR 0003 / #66，切换 PR 接管稳定名；nginx 版已退役）。

## 关键事实（已从源码核实）

- codex 的 `--listen` 单传输绑定：平台通道（ws 4500 实例）与 paseo 通道（paseo daemon spawn 的 stdio 实例）必须各自独立进程，supervisord 各自独立重启（B1）
- codex CLI 的 wire_api 只支持 responses；new-api 收到 /v1/responses 后自动转上游 chat.completions，codex 直连即可，无需 codex login / cc-switch 本地路由
- 两实例共享 `/root/.codex`（凭证 + rollout 会话，PVC）与 `/workspace`（PVC）；paseo 状态在 `/root/.paseo`（独立 PVC，spawn 的 codex 会话独立于 app-server）
- paseo daemon 绑 `0.0.0.0:6767`（pod 内），入口经集群私有内网链路（CoreDNS rewrite → 私有 Traefik websecureinternal → IngressRoute 通配 → worker-router → control-plane vhost 按 Host 分发到 worker Service，ADR 0015）；鉴权 PASEO_PASSWORD 由 Secret 注入，`/api/health` 免鉴权供探针

## 目录结构

| 文件/目录 | 说明 |
| --- | --- |
| `../../agents/codex/resident/Dockerfile` | node:24-trixie-slim digest pin + supervisord + bubblewrap；依赖经 worker-package*.json lockfile 全图安装（**控制面供给的 worker 镜像构建线，保留**） |
| `../../agents/codex/worker-package.json` / `../../agents/codex/worker-package-lock.json` | codex/paseo 依赖图真源（npm ci 精确安装；版本变更改 package 后重新生成 lock） |
| `../platform/Dockerfile.llm-gateway-v2` | Go 网关 v2 镜像（stdlib-only 二进制 + distroless 运行时，digest pin；ADR 0003；nginx 版已退役） |
| `../../agents/codex/supervisord.conf` | 双实例进程拓扑定义（codex-app-server / paseo-daemon）——worker 镜像内容（改 = 镜像内容变更，走 SOP） |
| `config/codex-config.toml` | codex 配置参照（`internal/agents/codex/defaults/` embed 副本的对源；控制面投影用 embed 副本） |
| `config/model-catalog.json` | codex 模型目录参照（同上，embed 对源；网关自定义模型窗口/思考档位） |
| `config/paseo-config.json` | paseo daemon 配置模板（同上，embed 对源） |
| ~~`manifests/namespace.yaml` / `paseo-ingress.yaml` / `worker-router.yaml`~~ | 已移库 infra-gitops `apps/prod/agents/`（ADR 0016 静态面接管，Flux reconcile；~~`deploy/platform/control-plane.yaml` / `control-plane-rbac.yaml`~~ 同） |
| ~~`manifests/llm-gateway-v2.yaml`~~ | 已移库 infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`（ADR 0016 决策 7 第二步，PR #10；`__NODE_IP__` 已换节点 IP 字面值 ×2——决策 3，节点更换清单落该仓 README） |
| `manifests/llm-gateway-secrets.yaml.example` | 网关上游配置模板（真实对象集群侧 bootstrap，仓库零密钥） |
| `manifests/secrets.yaml.example` | happy-secrets 模板（worker 共享密钥；对象名历史遗留，happy 已退役 #56） |
| ~~`manifests/codex-worker*.yaml`~~ | 已删除（#110 供给面退役：worker 由控制面供给，不再有 baseline manifest） |
| ~~`scripts/gen-workers.sh`~~ | 已删除（同上） |
| ~~`users.txt.example`~~ | 已删除（#110：唯一消费者 gen-workers.sh 已退役） |
| `scripts/bootstrap-secrets.sh` | 集群侧密钥引导/校验（逐对象逐键；`--fix` 才写） |
| ~~`scripts/apply.sh`~~ | 已删除（ADR 0016 决策 6/7：网关线随 PR #10 移库后整体退役——静态面部署职责全归 Flux；secrets 校验入口 = `bootstrap-secrets.sh` 直调） |
| `scripts/verify.sh` | 基础设施冒烟（pod/PVC/网关鉴权/paseo 接线；worker 冒烟由平台侧 live 验证承担） |
| ~~`scripts/rollback.sh`~~ | 已删除（ADR 0016 决策 6：回滚语义 git 化——infra-gitops git revert / bump PR 回退旧 tag） |
| ~~`scripts/build-images.sh`~~ | 已删除（本地构建直推 `:main` 与发布链/红线冲突——正式镜像流只走 CI；镜像构建与冒烟由 CI 承担） |

## 部署（RKE2 core-01）

前置（一次性）：

1. 节点可拉私有 GHCR 镜像：`/etc/rancher/rke2/registries.yaml` 写 ghcr.io 凭据后 `systemctl restart rke2-server`（节点配置归 infra-clusters 仓库管辖，见 lorelum/infra-clusters#1；重启 = 单节点控制面 1-2 分钟不可用，挑 CI 空闲时段）
2. `git clone https://github.com/lorelum/agent-platform`（具 repo 读权限的凭据）
3. 密钥引导（密钥出库 #22：仓库零密钥，真实 Secret 仅存集群）：
   `./scripts/bootstrap-secrets.sh --fix`（逐对象逐键；缺哪个列哪个再补，敏感值不回显）
   轮换 = live patch 零 PR：`kubectl -n agents patch secret <name> -p '{"stringData":{"<key>":"<新值>"}}'`
   （网关键经 Secret watch 热载零重启；happy-secrets 类键需对应 `rollout restart`。
   age/sops 不再用于入库密文；age 保留给离线加密备份）
   跨集群迁移管道（含 jq 元数据清洗）见 `docs/acceptance/rke2-migration.md` 阶段 1.1

日常：

```bash
cd agent-platform/deploy/baseline
./scripts/bootstrap-secrets.sh     # 密钥存在性校验（不写值；--fix 才写）
./scripts/verify.sh                # 基础设施冒烟（人工项除外）
```

改配置 / 回滚：

```bash
vi config/codex-config.toml       # 改后同步 internal/agents/codex/defaults/ embed 副本（控制面投影真源）
# 静态面（ns/CP/router/ingress/网关）回滚 = infra-gitops 对应 PR 的 git revert，
# 或 bump PR 回退旧 image tag（ADR 0016）
```

worker 扩缩容 / 镜像升级：走控制面（容器 API / framework_images，见下方「关键注意」升级路径）。

## paseo 暴露面（#193 RKE2 内网化：集群私有域 + IngressRoute，控制面供给 worker 的手机通道）

> 形态：**CoreDNS rewrite（`*.internal.lorelum.com` → 私有 Traefik，集群既有设施）→ websecureinternal（TLS 终止）→ IngressRoute 通配（`*.agent.internal.lorelum.com`）→ worker-router → control-plane vhost 分发**（ADR 0015，取代 #166 的 CF 橙云公网线——CF `*` 通配、`tls-lorelum-com` 与 1Panel 续期流程全部退出平台依赖面）。路由表 = kube-dns，零自维护路由状态；worker 增删/wake/release/purge 零路由动作。
>
> 对外 hostname：`ctr-<hex12>.agent.internal.lorelum.com`（前缀+hex12 = 容器 ID = k8s 对象名三合一；前缀单一真源 `lifecycle.PaseoHostnamePrefix`；裸 hex12 不可行——DNS label 不得数字开头）。
>
> 证书 = cert-manager 单一源通配（`*.agent.internal.lorelum.com`，LE DNS-01 自动签发续期；Certificate 由 infra-gitops 登记落 agents ns，本目录只消费）。迁移执行（含前置检查与回滚 checkpoint）见 `docs/acceptance/rke2-migration.md`。

前置（集群侧一次性核对）：

1. agents ns 的通配证书 Secret（`agents-agent-internal-tls`）READY=True（cert-manager 经 infra-gitops Certificate 签发；历史：apply.sh 的 ingress 步曾 fail-closed 校验，静态面接管后由 Certificate 供给保证）
2. REALITY 链路预检通过（随机域 → 预期 Traefik 404；迁移 runbook 阶段 0.3——设备侧后缀分流 + 远端解析的实证门禁）

手机配对：paseo app（浏览器 web app）添加 daemon，地址 `ctr-<容器ID>.agent.internal.lorelum.com`（如 `ctr-8ac18cbbc01a.agent.internal.lorelum.com`，与 kubectl 对象名一致）+ PASEO_PASSWORD（worker 共享 Secret `happy-secrets` 的 `paseo-password`）。

注意：

- **worker 的 paseo hostname 首启固化不回写**：daemon 的 `config.json` 首启从 ConfigMap 模板初始化后固化在 PVC，hostnames 派生仅对**新供给** worker 生成（reconcile 不回写存量）；迁移（方案 B）后全部 worker 重新供给，自动按新形态派生
- 通配面 = `*.agent.internal.lorelum.com`：vhost 正则（`^ctr-[0-9a-f]{12}\.`）是最终门禁，杂名/旧格式（含 `worker-`/`paseo-` 旧前缀）一律 404 不拨号；该域全集群仅此一条通配路由（集群「Agent 专属 Host」约定，与 `*.internal.lorelum.com` 无冲突）
- 手机链路 = 浏览器 web app + 集群既有内网代理（https 页面强制 wss，明文入口不存在）
- released（Scale 0）期间子域 502（endpoints 空）；wake 自动恢复；purge 删 Service 立即断（404）
- control-plane 重启 = 手机通道断几秒（CP 为数据面组件；#132 Recreate 单副本，频率 = 镜像发布节奏）

## control-plane 常驻化（#132；**manifest 已移库 infra-gitops `apps/prod/agents/`，ADR 0016**——本节为历史执行记录，RKE2 迁移见 docs/acceptance/rke2-migration.md）

正式生产入口 = 集群内 Deployment（manifest 现归 infra-gitops，接管验收 2026-09-26 B 段四项全过）：replicas=1 + Recreate（SQLite 单写者 + reconcile 单所有权，禁双活）、in-cluster 认证（**不设任何 `CONTROL_PLANE_K8S_*` env**，config 层自动发现 SA 投影，token 轮换由 client/RESTLogReader 按文件跟随）、dial FQDN 与网关地址走代码默认（零桥接 env）、业务 Secret 经 `control-plane-secrets` secretKeyRef 注入（`CONTROL_PLANE_TOKEN` / `CONTROL_PLANE_GATEWAY_ADMIN_TOKEN`）、DB 落 `/data` PVC、vhost 监听 `$(POD_IP):8091`（downward API，具体 IP 字面量校验零改动）。RBAC 同库（`control-plane-rbac.yaml`）。

**灾难重建 / 首次迁移（DB 为 WAL 模式——不能只拷主文件；ADR 0016 后对象面由 Flux 拉回，手工只剩灌库）**：

1. 集群侧创建业务 Secret（占位模板 `deploy/platform/control-plane-secrets.yaml.example`，经 bootstrap-secrets.sh）
2. infra-gitops 侧恢复静态面：`apps/prod/agents/` 在 Flux 管理下即自愈拉回（ns/CP/PVC/router/ingress 全部对象；无需手工 apply）
3. 对象就位后：`kubectl -n agents scale deploy control-plane --replicas=0` → 向 PVC 灌入迁移 DB（临时 pod kubectl cp，WAL 先收口——见下；覆盖空库并删除其 `-wal`/`-shm`）→ `kubectl -n agents scale deploy control-plane --replicas=1`（scale 0/1 是一等动作，replicas 不入 Git 不被顶回，ADR 0016）
4. WAL 收口（源库侧）：`sqlite3 <源库> "PRAGMA wal_checkpoint(TRUNCATE);"`——`.db-wal`/`.db-shm` 应清零/消失
5. 核对迁移一致性：容器 / session / catalog / 审计记录与迁移前快照逐项对拍
6. 验收：API healthz/readyz、worker provision/release/wake/purge 冒烟、手机通道探针 + 实连（worker-router 与 ingress 均归 Flux，无需手工接线）

**CP 镜像瘦身（#211）**：生产 CP 只包含静态 Go 二进制、系统 CA 与 UID/GID 1000 的 `/data`，默认 TCP；worker 的 Node/TS runtime 不变。源码 stdio 开发自备 Node，并先构建 `workers/ops-runtime/dist`，不使用生产 CP 镜像。PVC 挂载的写权限仍由 infra-gitops 的 runAsUser/runAsGroup/fsGroup 1000 保证。

本次回退以 infra-gitops 将 CP image pin 改回已验证旧 tag 为主，保持 Recreate 与 SQLite 单写者，不删 PVC。镜像瘦身不改变 DB schema；若同时发布其他 DB 变更，须单独确认旧二进制兼容性。下述历史 host 路径保持原状，本单不新增或撤销其支持，也不以调查该路径作为镜像瘦身的前置条件。

**回滚（单写者纪律——任何时刻只允许一个 control-plane 写同一 SQLite）**：

1. `kubectl -n agents scale deploy control-plane --replicas=0`，确认 Pod 退出
2. 从 PVC 导出 DB（临时 pod kubectl cp）+ WAL checkpoint（同上）
3. 确认无集群 CP Pod 运行后，启动 host CP（cp-env.sh，DB 指回宿主机路径）
4. worker-router 恢复 manual-Endpoints 形态（无 selector Service + 节点内网 IP:8091）

**升级（ADR 0016 / #206）**：本仓发布 PR（不预引 manifest tag）→ merge → main CI 绿 → `git tag` 打在 merge commit → release-retag 从该 commit 的 `sha-*` 零重建复制。CP/网关镜像变更经 **infra-gitops bump PR** → merge → Flux rollout；worker 镜像可拉取后，更新 CP 管理 API `/v1/framework-images/{framework}` 的 DB 映射 → reconcile 滚动 worker。首次配置内化必须先停 CP、备份并离线初始化有效旧映射，再升级 CP 和移除旧 image env，见[运维手册](../../docs/acceptance/ops-runbook.md#worker-镜像映射初始化升级与回退206)。⚠️ 全仓统一 tag 同时 stamp 发布镜像（清单以 CI release-retag 为准），**严禁复用已占用 tag**；提前 bump/更新映射会导致 ImagePullBackOff。

## 版本 pin 清单

项目 Node 基线统一为 24：本地开发按根目录 `.nvmrc` 选择版本，CI 使用 Node 24，worker builder/runtime 固定同一 Debian 13 镜像 digest。PR CI 在最终 worker 镜像内检查 CLI、supervisord、Paseo health 和 runtime IPC；这不替代生产配对、语音模型与集群沙箱验收。

| 项 | 值 | 出处 |
| --- | --- | --- |
| node 基础镜像 | `node:24-trixie-slim@sha256:8ec5d755…`（worker builder/runtime，Debian 13） | Docker Hub registry 解析 |
| codex CLI（上游版本） | `@openai/codex@0.153.4`（v1.3 起；0.147 为 v1.1 及以前） | VPS 运行版本采集（= AP-03 实测版本）；真源 `../../agents/codex/worker-package.json`；paseo 0.7.2 兼容线 spike 验证 |
| paseo CLI（v1.3 新增） | `@getpaseo/cli@0.7.2` | paseo daemon 接入 worker（#33，方案 A）；真源 `../../agents/codex/worker-package.json` |
| codex/paseo 传递依赖 | `../../agents/codex/worker-package-lock.json` 全图锁定（含 integrity） | `npm install --package-lock-only` 生成；镜像内 `npm ci` 精确安装 |
| 封装版本（本仓镜像） | git tag（如 `baseline-v1.0`），CI 双打 `main` + `sha-<short>` | 发布流见 ci.yml（retag 复用 main 产物） |
| llm-gateway-v2 基础镜像 | `golang:1.26-alpine@sha256:5cb67f19…`（builder，go1.26.10）、`gcr.io/distroless/static-debian13:nonroot@sha256:d6206787…`（runtime） | Docker Hub / gcr.io registry 解析（PR #67 review M2；static 含 ca-certificates 供 apiserver https）。builder 旧 digest `ce864e72…` 产出 go1.26.8，低于 CVE-2026-111943 要求的 1.26.10；runtime 旧 digest `afa5c872…` 为 debian12 分支，CA 包停在 20250419~deb12u1 仍放行 emSign ECC Root CA - G3（F-08），debian13 变体 148 张证书与宿主一致 |
| control-plane 基础镜像 | `golang:1.26-alpine`（builder，浮动 tag，当前 go1.26.10）、`gcr.io/distroless/static-debian13:nonroot@sha256:d6206787…`（runtime） | 同网关线的信任库修复（F-08）；builder 用浮动 tag 而非 digest pin，换代即跟进补丁。runtime 从 debian12 换到 debian13 后 CA 数为 148、与宿主逐张一致。`USER 1000:1000` 不变：distroless 两个分支均无 UID 1000 条目，该写法不依赖 `/etc/passwd`；`/data` 由 PVC 覆盖（无 PVC 时用镜像内 `--chown=1000:1000` 的目录） |

## 关键注意

- codex app-server 非回环 ws 监听强制鉴权（0.147.0 实测）：token 在 happy-secrets（worker 共享 secrets，名历史遗留）的 `codex-ws-token`，容器启动经 env 写 `/run/codex-ws-token`；平台期控制面复用同值连 ws。
- codex 沙箱（bwrap）在容器内可用需要 `seccompProfile` + `appArmorProfile` 双 Unconfined（B3.5 实测），以及 `hostUsers: false` + `procMount: Unmasked`（bubblewrap 0.12 需挂载未屏蔽的 /proc）。`procMount: Unmasked` 属安全面变化。容器保持非特权，内层沙箱承担模型命令执行隔离。`codex exec` 默认 read-only 沙箱，写操作需显式 `--sandbox workspace-write`。
- 每个 worker 独立 PVC ×3：/workspace、/root/.codex（凭证+会话）、/root/.paseo（paseo daemon 状态/配对）。**PVC 别删、回滚永不触碰**。（/root/.happy PVC 随 happy 退役 #56 清理）
- 共享一个中转站 key：全部会话共享配额/计费。网关化后（PR② 起）key 仅网关 pod 持有，上游换血对 worker 透明。
- 密钥出库（#22 / AP-11 §6.7）：真实密钥仅存集群 Secret（bootstrap 创建），仓库只留 `*.example`；轮换 = live patch 零 PR。回滚到出库前 tag（≤v1.1）后，旧密文 key 可能已轮换作废——需要密钥操作时用 `bootstrap-secrets.sh` / `kubectl patch` 恢复，勿重放旧密文。
- 模型通道：用中转站 OpenAI 协议通道的模型；Anthropic 通道无法接 codex（responses→messages 转换不支持）。
- **llm-gateway-v2（Go 自研网关，ADR 0003 / Issue #66）**：**已接管稳定服务名 `gateway:8080`**（worker 调用地址零变化；切换 = apply_gateway 分阶段——工作负载 Ready 后才切同名 Service selector 并校验 endpoints，异常自动弹回 selector，最后幂等退役 nginx 对象）。配置热载（Secret watch——集合路径 + fieldSelector；k8s 1.36 单对象路径 watch 被当作 get，v2.0 live 教训 #68）；管理面 `gateway-admin-v2:8081`（Bearer admin-token，Secret 第三键，bootstrap 创建）；轮换 = kubectl patch 零重启。nginx 版已退役（镜像 `baseline-v1.x` 留存 GHCR）。**manifest 已移库 infra-gitops `apps/prod/agents/`（ADR 0016 PR2，接管验收 2026-09-27 五项全过：零重启/零漂移/管理者纯正/探针不变/字面值对拍）；镜像 tag 现为该仓 pin（baseline-v2.15，#186 起业务线见 git 史）**，基础镜像 digest 已 pin（builder Dockerfile 位于 deploy/platform）。
- ws 4500 与 paseo 6767 仅集群内 Service；paseo 入口唯一经集群私有内网链路（CoreDNS rewrite → 私有 Traefik websecureinternal → IngressRoute，ADR 0015）。
- paseo 手机通道的 **agent 会话**（draft → provider 选 codex）经 `codex app-server` 协议驱动——不弹 CLI trust 询问、不写回 config.toml（未预置 trust 的新目录实测可建 agent），故无需独立 CODEX_HOME/自定义 provider（codex-paseo 曾验证后判定冗余移除）。**terminal 会话**（跑 `codex` CLI TUI）才会弹 trust 询问并写回 PVC 配置——已弃用，手机走 agent 会话。主 codex 的 trust 预置段（`projects."/"` + `projects."/workspace"`，精确匹配不继承父目录）为 CLI/terminal 兜底保留。
- Codex 配置所有权（#273）：ConfigMap 只提供初始 TOML，首次启动复制到 `/root/.codex/config.toml`（PVC），旧平台链接迁移为普通文件；已有用户文件不覆盖，重启/重建及 release/wake 保留。平台模板更新不覆盖用户配置；文件可写不代表所有设置实时生效。
- 默认 catalog 仅保留 `deepseek/deepseek-v4-flash` 完整条目作为 Profile 渲染模板与未绑定时兜底。目录仍由平台管理；TOML 默认指向 `/etc/codex-config/model-catalog.json`。用户改用自定义路径后，Profile 激活只更新平台目录，不保证 Codex 读取它。
- 部署回归：新 worker 确认 TOML 为可写普通文件；旧 worker 确认链接迁移。修改 TOML 后重启、同 PVC 重建及 release/wake，确认内容保留；默认路径下激活 Profile，确认 Codex 读取新目录。平台模板更新不得覆盖用户 TOML。
- 模型名注意：llm-gateway 转发的模型带 provider 前缀（`deepseek/deepseek-v4-flash`，非 `deepseek-v4-flash`）；paseo 建 agent 须显式指定模型（CLI `--model` 或 app 选自定义模型——paseo 默认 gpt-6-astra 网关无此 channel）。codex `model_reasoning_effort` 由 paseo 经 `config/read` 读 config.toml 后随 thread 传递（模型不支持则忽略）。
- 上下文窗口：codex 本地模型表不认识网关自定义模型（fallback 272k×95%≈258k）；`config/model-catalog.json`（model_catalog_json 指向）提供真实窗口/思考档位，改其中 context_window 即调窗口（显示 = 值×95%；deepseek/GLM 真实 1M，默认 400k）。catalog 的 `apply_patch_tool_type` 必须 null（freeform → new-api 非 function 工具 400，#5938 同族）。
- 镜像 tag 策略（v2.15 起三线统一；worker 线此前为 digest pin + 事后回填，已随该版退役；ADR 0016 后三线 manifest 全在 infra-gitops，本仓只剩 builder Dockerfile 与代码）：
  - **网关线（ADR 0016 后）**：manifest 与 image tag pin 均在 infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`。网关镜像内容变更（Dockerfile.llm-gateway-v2 / cmd/llm-gateway / internal/gateway）走双仓发布链：本仓 PR → tag → retag → infra-gitops bump PR 改 image tag（#52/#54/#59 三次补漏教训的"变更必须伴随 tag 前进"语义，由 bump PR 承载）。
  - **CP 线（ADR 0016 后）**：CP manifest 已移库 infra-gitops——本仓 PR 只管代码；merge + retag 后在 infra-gitops 侧 bump `control-plane` image tag（双仓 SOP）。
  - **worker 线（#206 配置内化）**：无 worker manifest（#110）；期望态为 CP SQLite `framework_images`，不再经 `CONTROL_PLANE_WORKER_IMAGE_REPOSITORY` / `CONTROL_PLANE_WORKER_IMAGE_TAG` 环境变量配置。worker 镜像构建与共享 `baseline-vX.Y` tag 纪律不变；登记映射不代表实现该框架 runtime adapter。
  - 共同顺序：发布 PR → merge → main CI 绿 → `git tag` → release-retag（零重建）→ CP/网关有变更时 infra-gitops bump；worker 有变更时通过管理 API 更新框架映射。worker-only 升级不触碰静态面、不重启 CP。
- 定版打 tag 前置条件：tag 指向的 commit 其 main CI 须已完成（CI 会把该 commit 的 `sha-<short>` 镜像复制为 `baseline-*` tag，零重建；main CI 未跑完或产物缺失时 tag run 显式失败）。
- **worker 镜像升级路径（#206，DB 期望态）**：镜像相关内容（agents/codex/resident/Dockerfile / supervisord.conf / worker-package*）→ 本仓 PR → merge / CI → 不可复用的 `baseline-vX.Y` tag → release-retag → 管理 API 更新该框架 repository/tag。这是**该框架全部受管 worker**的期望态变更：running 在后续 60s reconcile 中滚动；released 更新模板但保持 0 副本。HTTP 200 仅证明 DB 提交，不证明 rollout 完成，需核对实际 pod image、副本与 IPC。**反模式：`kubectl set image` / `kubectl edit` worker 镜像**——下一轮会按 DB 映射修回；纳管镜像不同的 worker 也会按该全局映射收敛，不自动改写映射。
  > 历史（digest pin 时代，v2.14 及以前）：期望态 env 为 `CONTROL_PLANE_WORKER_IMAGE_DIGEST`，tag 打完后需从 CI run 产物复制权威 64 位 digest 再回填 manifest（手抄日志易截断，live 踩过）——回填必须随下一个发布 PR 提交。该环节已随 tag pin 退役，事故形态（截断 digest 被启动校验拒收）一并消灭。
