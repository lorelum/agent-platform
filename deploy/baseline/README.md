# Codex Worker + Paseo 基线（k3s 可复现部署）

> 已验证并固化的部署基线。**worker 供给面已退役（#110，2026-09）：本目录不再部署/生成 worker manifest——worker 由控制面供给与纳管**（adopt + env digest 期望态）；现存内容 = 基础设施（ns/密钥引导/网关/隧道）+ worker 镜像构建线（Dockerfile/依赖/supervisord，控制面供给的就是这个镜像）。
> 改动需走 PR 并在验证计划内回归。
> happy 已退役（#56，2026-09-07）；手机通道 = paseo。

## 架构

```text
手机 Paseo App ──► worker-<hex12>.lorelum.com（命中 zone 既有 * 通配，橙云）
                      ↓
                 CF 边缘（Universal SSL 覆盖 *.lorelum.com；源站真 IP 不暴露）
                      ↓
                 k3s Traefik 443（TLS 终止；Ingress 通配 host，#166/ADR 0012）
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
- paseo daemon 绑 `0.0.0.0:6767`（pod 内），公网经 CF 橙云（zone `*` 通配）→ Traefik Ingress → worker-router → control-plane vhost 按 Host 分发到 worker Service（#166/ADR 0012；cloudflared/tunnel 已全线退役 #139）；鉴权 PASEO_PASSWORD 由 Secret 注入，`/api/health` 免鉴权供探针

## 目录结构

| 文件/目录 | 说明 |
| --- | --- |
| `Dockerfile.codex-worker` | node:20-slim digest pin + supervisord + bubblewrap；依赖经 worker-package*.json lockfile 全图安装（**控制面供给的 worker 镜像构建线，保留**） |
| `worker-package.json` / `worker-package-lock.json` | codex/paseo 依赖图真源（npm ci 精确安装；版本变更改 package 后重新生成 lock） |
| `Dockerfile.llm-gateway-v2` | Go 网关 v2 镜像（stdlib-only 二进制 + distroless 运行时，digest pin；ADR 0003；nginx 版已退役） |
| `supervisord.conf` | 双实例进程拓扑定义（codex-app-server / paseo-daemon）——worker 镜像内容（改 = 镜像内容变更，走 SOP） |
| `config/codex-config.toml` | codex 配置参照（`internal/k8s/defaults/` embed 副本的对源；控制面投影用 embed 副本） |
| `config/model-catalog.json` | codex 模型目录参照（同上，embed 对源；网关自定义模型窗口/思考档位） |
| `config/paseo-config.json` | paseo daemon 配置模板（同上，embed 对源） |
| `manifests/namespace.yaml` | namespace `agents` |
| `manifests/llm-gateway-v2.yaml` | 网关 Deployment + 双 Service（gateway 数据面/gateway-admin-v2 管理面）+ RBAC + 双 NetworkPolicy（`__NODE_IP__` 由 apply.sh 渲染） |
| `manifests/llm-gateway-secrets.yaml.example` | 网关上游配置模板（真实对象集群侧 bootstrap，仓库零密钥） |
| `manifests/secrets.yaml.example` | happy-secrets 模板（worker 共享密钥；对象名历史遗留，happy 已退役 #56） |
| `manifests/paseo-ingress.yaml` | paseo 暴露面公网入口：Traefik 通配 Ingress（*.lorelum.com → worker-router:8091，#166 一级化） |
| `manifests/worker-router.yaml` | vhost 接线 Service（selector → 常驻化 control-plane pod:8091，#132；#166 自 paseo-router 改名；文件头含切换 runbook 与回滚步骤） |
| `users.txt.example` | 用户名清单模板（真实 users.txt 不入库） |
| ~~`manifests/codex-worker*.yaml`~~ | 已删除（#110 供给面退役：worker 由控制面供给，不再有 baseline manifest） |
| ~~`scripts/gen-workers.sh`~~ | 已删除（同上） |
| ~~`users.txt.example`~~ | 已删除（#110：唯一消费者 gen-workers.sh 已退役） |
| `scripts/bootstrap-secrets.sh` | 集群侧密钥引导/校验（逐对象逐键；`--fix` 才写） |
| `scripts/apply.sh` | ns → ConfigMap 校验 → 网关 → paseo ingress（`all`/`infra`/`status`；worker 不在部署范围，#110；cloudflared 已退役 #139） |
| `scripts/verify.sh` | 基础设施冒烟（pod/PVC/网关鉴权；worker 冒烟由平台侧 live 验证承担） |
| `scripts/rollback.sh` | 双档回滚（rollout undo 快 / tag+apply 慢，secrets-exclude；**只回滚基础设施**，worker 归控制面管）；PVC/Secret 永不回滚 |
| `scripts/build-images.sh` | 本地开发构建推 GHCR（正式镜像流 = CI） |

## 部署（VPS）

前置（一次性）：

1. k3s 可拉私有 GHCR 镜像：`/etc/rancher/k3s/registries.yaml` 写 ghcr.io 凭据后 `systemctl restart k3s`
2. `git clone https://github.com/lorelum/agent-platform`（具 repo 读权限的凭据）
3. 密钥引导（密钥出库 #22：仓库零密钥，真实 Secret 仅存集群）：
   `./scripts/bootstrap-secrets.sh --fix`（逐对象逐键；缺哪个列哪个再补，敏感值不回显）
   轮换 = live patch 零 PR：`kubectl -n agents patch secret <name> -p '{"stringData":{"<key>":"<新值>"}}'`
   （网关键经 Secret watch 热载零重启；happy-secrets 类键需对应 `rollout restart`。
   age/sops 不再用于入库密文；age 保留给离线加密备份）

日常：

```bash
cd agent-platform/deploy/baseline
./scripts/apply.sh all            # 或 infra / status（worker 不在部署范围，#110）
./scripts/verify.sh               # 基础设施冒烟（人工项除外）
```

改配置 / 回滚：

```bash
vi config/codex-config.toml       # 改后同步 internal/k8s/defaults/ embed 副本（控制面投影真源）
./scripts/rollback.sh undo                                     # 快档（默认 = 基础设施 deployment）
./scripts/rollback.sh tag baseline-v0.9                       # 慢档
```

worker 扩缩容 / 镜像升级：走控制面（容器 API / env tag，见下方「关键注意」升级路径）。

## paseo 暴露面（#166 一级化：CF 橙云 + Traefik 入口，控制面供给 worker 的手机通道）

> 形态：**CF 橙云（zone 既有 `*` 通配）→ k3s Traefik 443 通配 Ingress（`*.lorelum.com`，证书复用 `tls-lorelum-com`）→ worker-router → control-plane vhost 分发**（ADR 0012，取代 #139 的二级灰云线——灰云 DNS 答案暴露源站真 IP；二级通配 `*.worker` 不被 Universal SSL 覆盖、无法开橙云是当初灰云的硬约束）。路由表 = kube-dns，零自维护路由状态；worker 增删/wake/release/purge 零路由动作。
>
> 对外 hostname：`worker-<hex12>.lorelum.com`（前缀 `worker-` 为代码单一真源 `lifecycle.PaseoHostnamePrefix`；hex12 = 容器 ID 去掉 `ctr-`）。

前置（集群侧一次性核对，正常集群已满足——notify 等既有服务即此形态）：

1. zone 已有 `*` 通配 A 记录且**橙云**（源站 = Traefik LB 公网 IP）——worker-<hex12> 命中它，**CF 面板零新增零改动**
2. `tls-lorelum-com` Secret 存在且 SAN 含 `*.lorelum.com`（与 notify / headlamp 等既有服务共用；续期走 ops-runbook）
   > **实测注记（2026-09-17，本 VPS）**：证书签发/续期实际走 1Panel（lego）DNS-01 + CF DNS 账号——本 VPS → CF 权威 NS 的 **UDP 53 丢包**，lego 传播自检会 30 分钟超时，须勾选 1Panel「**跳过 DNS 校验**」（验证在 LE 服务端完成，不受影响，秒过）；导出路径与续期三步流程见 `docs/acceptance/ops-runbook.md`

上线切换（零中断顺序）：

0. **存量容器**：hostnames 首启派生不回写（见下注意），二级线创建的容器白名单固化 `paseo-<hex12>.worker.lorelum.com`——切换后逐个改写（步骤 4）
1. `kubectl -n agents apply -f manifests/worker-router.yaml`（新 Service 先就位；apply.sh infra 链含 ingress 步骤）
2. `kubectl -n agents apply -f manifests/paseo-ingress.yaml`（backend 切 worker-router、host/tls 切 `*.lorelum.com`/`tls-lorelum-com`，Traefik 热载）
3. **CP 域后缀切换**：`kubectl -n agents set env deploy/control-plane CONTROL_PLANE_PASEO_DOMAIN_SUFFIX=lorelum.com`（manifest 已带该值；Recreate 重启闪断几秒）——此后新建 worker 派生 `worker-<hex12>.lorelum.com`
4. **存量 worker 白名单改写**（#139 已演练同款）：release → 改 PVC 内 `/root/.paseo/config.json` 的 hostnames（旧域名 → `worker-<hex12>.lorelum.com`，sed 或 exec）→ 删 pod 重建 → 手机重新配对（地址已变）
5. **验证新线**：新建 worker → 手机（或 curl）访问 `worker-<hex12>.lorelum.com` 全链 + WS；既有服务（notify 等）不受影响；`docs/acceptance` 记录
6. **老线退役**：
   - CF 面板删 `*.worker.lorelum.com` 灰云 A 记录（**真 IP 泄漏源，删除即达标**）
   - `kubectl -n agents delete secret tls-worker-lorelum-com --ignore-not-found`（退出 90 天续期清单）
   - `kubectl -n agents delete svc paseo-router --ignore-not-found`（改名残留旧对象）

手机配对：paseo app 添加 daemon，地址 `worker-<容器ID去掉ctr->.lorelum.com`（如 `worker-8ac18cbbc01a.lorelum.com`）+ PASEO_PASSWORD（worker 共享 Secret `happy-secrets` 的 `paseo-password`）。

注意：

- **存量 worker 的 paseo hostname 不会自动回写**：daemon 的 `config.json` 首启后固化在 PVC，hostnames 派生仅对**新供给** worker 生成（reconcile 不回写存量）。手动改 pod 内 `/root/.paseo/config.json` 只能用于临时验证（live 实测：修补 hostnames 并重启后手机连接仍 403 被拒）。正式处理：新建 worker 自动生成；存量重新供给并重新配对
- 通配面 = `*.lorelum.com`：vhost 正则（`^worker-[0-9a-f]{12}\.`）是最终门禁，杂名/旧格式一律 404 不拨号；既有服务为显式 host Ingress，Traefik 优先级显式恒胜通配，互不影响（#166 前置已核全集群无通配 host）
- 大陆 → CF 免费版路由可能绕远：手机延迟若明显回退，回滚 = env + ingress 回滚（分钟级；CF 侧零改动故零成本）
- released（Scale 0）期间子域 502（endpoints 空）；wake 自动恢复；purge 删 Service 立即断（404）
- control-plane 重启 = 手机通道断几秒（CP 为数据面组件；#132 Recreate 单副本，频率 = 镜像发布节奏）

## control-plane 常驻化（#132）

正式生产入口 = 集群内 Deployment（`deploy/platform/control-plane.yaml`）：replicas=1 + Recreate（SQLite 单写者 + reconcile 单所有权，禁双活）、in-cluster 认证（**不设任何 `CONTROL_PLANE_K8S_*` env**，config 层自动发现 SA 投影，token 轮换由 client/RESTLogReader 按文件跟随）、dial FQDN 与网关地址走代码默认（零桥接 env）、业务 Secret 经 `control-plane-secrets` secretKeyRef 注入（`CONTROL_PLANE_TOKEN` / `CONTROL_PLANE_GATEWAY_ADMIN_TOKEN`）、DB 落 `/data` PVC、vhost 监听 `$(POD_IP):8091`（downward API，具体 IP 字面量校验零改动）。RBAC 复用 `deploy/platform/control-plane-rbac.yaml`（SA 已存在，Pod 挂同一 SA）。host 形态（VPS 二进制 + `~/cp-env.sh`）降级为**回滚包**，观察期结束后删除。

**首次迁移（DB 为 WAL 模式——不能只拷主文件）**：

1. 集群侧创建业务 Secret（占位模板 `deploy/platform/control-plane-secrets.yaml.example`，值与 cp-env.sh 同源同值）
2. 停 host CP → 确认进程退出（`pgrep -af control-plane` 为空）
3. WAL 收口：`sqlite3 /root/.agent-platform/control-plane.db "PRAGMA wal_checkpoint(TRUNCATE);"`——`.db-wal`/`.db-shm` 应清零/消失；仍在则按合并后状态一并备份
4. 建 PVC 灌数据：`kubectl -n agents apply -f deploy/platform/control-plane.yaml`（PVC 创建、Deployment 以空库起；对象已显式 `namespace: agents`，命令再带 `-n` 双保险）→ `kubectl -n agents scale deploy control-plane --replicas=0` → 向 PVC 灌入迁移 DB（local-path 节点目录直拷或临时 pod kubectl cp，覆盖空库并删除其 `-wal`/`-shm`）→ scale 1
5. 核对迁移一致性：容器 / session / catalog / 审计记录与迁移前快照逐项对拍
6. worker-router 切 selector（runbook 见 `manifests/worker-router.yaml` 头注释）
7. 验收：API healthz/readyz、worker provision/release/wake/purge 冒烟、手机通道探针 + 实连

**回滚（单写者纪律——任何时刻只允许一个 control-plane 写同一 SQLite）**：

1. `kubectl -n agents scale deploy control-plane --replicas=0`，确认 Pod 退出
2. 从 PVC 导出 DB（临时 pod kubectl cp）+ WAL checkpoint（同上）
3. 确认无集群 CP Pod 运行后，启动 host CP（cp-env.sh，DB 指回宿主机路径）
4. worker-router 恢复 manual-Endpoints 形态（无 selector Service + 节点内网 IP:8091）

**升级（镜像发布节奏）**：发布 PR 内 manifest 已预引 next tag（共享发布序列的空闲位，如 `baseline-v2.3`）→ merge → main CI 绿 → `git tag` 打在 merge commit → release-retag 从该 commit 的 `sha-*` 零重建复制 → `kubectl -n agents apply`（**仅 retag 完成后执行**——提前 apply = 镜像不存在，ImagePullBackOff 响亮失败；Recreate 重启 = 手机通道断几秒）。⚠️ tag 命名空间全仓库统一（一个 tag 同时 stamp 三镜像），**严禁复用已占用 tag**（v1.x = worker/旧 Bun CP 线、v2.0–v2.2 = 网关线）——复用会静默拉到旧镜像。

## 版本 pin 清单（实测验证过的组合）

| 项 | 值 | 出处 |
| --- | --- | --- |
| node 基础镜像 | `node:20-slim@sha256:2cf067…`（worker/runner）、`node:20@sha256:8f693…`（builder） | Docker Hub registry 解析 |
| codex CLI（上游版本） | `@openai/codex@0.153.4`（v1.3 起；0.147 为 v1.1 及以前） | VPS 运行版本采集（= AP-03 实测版本）；真源 `worker-package.json`；paseo 0.7.2 兼容线 spike 验证 |
| paseo CLI（v1.3 新增） | `@getpaseo/cli@0.7.2` | paseo daemon 接入 worker（#33，方案 A）；真源 `worker-package.json` |
| codex/paseo 传递依赖 | `worker-package-lock.json` 全图锁定（含 integrity） | `npm install --package-lock-only` 生成；镜像内 `npm ci` 精确安装 |
| 封装版本（本仓镜像） | git tag（如 `baseline-v1.0`），CI 双打 `main` + `sha-<short>` | 发布流见 ci.yml（retag 复用 main 产物） |
| llm-gateway-v2 基础镜像 | `golang:1.26-alpine@sha256:ce864e72…`（builder）、`gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872…`（runtime） | Docker Hub / gcr.io registry 解析（PR #67 review M2；static 含 ca-certificates 供 apiserver https） |

## 关键注意

- codex app-server 非回环 ws 监听强制鉴权（0.147.0 实测）：token 在 happy-secrets（worker 共享 secrets，名历史遗留）的 `codex-ws-token`，容器启动经 env 写 `/run/codex-ws-token`；平台期控制面复用同值连 ws。
- codex 沙箱（bwrap）在容器内可用需要 `seccompProfile` + `appArmorProfile` 双 Unconfined（B3.5 实测三轮定位）；容器保持非特权，内层沙箱承担模型命令执行隔离。`codex exec` 默认 read-only 沙箱，写操作需显式 `--sandbox workspace-write`。
- 每个 worker 独立 PVC ×3：/workspace、/root/.codex（凭证+会话）、/root/.paseo（paseo daemon 状态/配对）。**PVC 别删、回滚永不触碰**。（/root/.happy PVC 随 happy 退役 #56 清理）
- 共享一个中转站 key：全部会话共享配额/计费。网关化后（PR② 起）key 仅网关 pod 持有，上游换血对 worker 透明。
- 密钥出库（#22 / AP-11 §6.7）：真实密钥仅存集群 Secret（bootstrap 创建），仓库只留 `*.example`；轮换 = live patch 零 PR。回滚到出库前 tag（≤v1.1）后，旧密文 key 可能已轮换作废——需要密钥操作时用 `bootstrap-secrets.sh` / `kubectl patch` 恢复，勿重放旧密文。
- 模型通道：用中转站 OpenAI 协议通道的模型；Anthropic 通道无法接 codex（responses→messages 转换不支持）。
- **llm-gateway-v2（Go 自研网关，ADR 0003 / Issue #66）**：**已接管稳定服务名 `gateway:8080`**（worker 调用地址零变化；切换 = apply_gateway 分阶段——工作负载 Ready 后才切同名 Service selector 并校验 endpoints，异常自动弹回 selector，最后幂等退役 nginx 对象）。配置热载（Secret watch——集合路径 + fieldSelector；k8s 1.36 单对象路径 watch 被当作 get，v2.0 live 教训 #68）；管理面 `gateway-admin-v2:8081`（Bearer admin-token，Secret 第三键，bootstrap 创建）；轮换 = kubectl patch 零重启。nginx 版已退役（镜像 `baseline-v1.x` 留存 GHCR，回滚走 `rollback.sh tag`）。镜像 tag `baseline-v2.7`（#156：预置组自助管理——网关侧 PUT/DELETE + rename 原子改键名 + 整对值唯一守卫，CP 侧 groups 视图带 baseURL/key 指纹、删除守卫与改名重绑；此前 v2.5 = #146 上游预置组 + profile 引用式绑定、v2.6 = #152 客户端远端状态映射修复，v2.2 为 443 直连矩阵 + 生效审计，v2.3/v2.4 为 CP 常驻化与 CA 根证书修复线——tag 命名空间共享，**网关与 CP 两条内容线同 PR 变更时取同一空闲 tag**；tag 经 main sha retag 创建，见版本清单），基础镜像 digest 已 pin。
- ws 4500 与 paseo 6767 仅集群内 Service；公网入口唯一经 CF 橙云 → k3s Traefik 443（#166 起；cloudflared/tunnel 全线退役 #139）。
- paseo 手机通道的 **agent 会话**（draft → provider 选 codex）经 `codex app-server` 协议驱动——不弹 CLI trust 询问、不写回 config.toml（未预置 trust 的新目录实测可建 agent），故无需独立 CODEX_HOME/自定义 provider（codex-paseo 曾验证后判定冗余移除）。**terminal 会话**（跑 `codex` CLI TUI）才会弹 trust 询问并撞只读 config——已弃用，手机走 agent 会话。主 codex 的 trust 预置段（`projects."/"` + `projects."/workspace"`，精确匹配不继承父目录）为 CLI/terminal 兜底保留。
- 模型名注意：llm-gateway 转发的模型带 provider 前缀（`deepseek/deepseek-v4-flash`，非 `deepseek-v4-flash`）；paseo 建 agent 须显式指定模型（CLI `--model` 或 app 选自定义模型——paseo 默认 gpt-6-astra 网关无此 channel）。codex `model_reasoning_effort` 由 paseo 经 `config/read` 读 config.toml 后随 thread 传递（模型不支持则忽略）。
- 上下文窗口：codex 本地模型表不认识网关自定义模型（fallback 272k×95%≈258k）；`config/model-catalog.json`（model_catalog_json 指向）提供真实窗口/思考档位，改其中 context_window 即调窗口（显示 = 值×95%；deepseek/GLM 真实 1M，默认 400k）。catalog 的 `apply_patch_tool_type` 必须 null（freeform → new-api 非 function 工具 400，#5938 同族）。
- 镜像 tag 策略（v2.15 起三线统一预引机制；worker 线此前为 digest pin + 事后回填，已随本版退役）：
  - **网关线**：manifest 引用不可变 tag `:baseline-v2.x` + `IfNotPresent`。**硬规则：网关镜像内容变更（Dockerfile.llm-gateway-v2）必须在同一 PR 内 bump manifest image tag 到 v-next**（#52/#54/#59 三次补漏教训的规则本源）。
  - **CP 线**：同规则——CP 镜像内容变更（Go 代码面 / agent-runtime 依赖面）同 PR bump `deploy/platform/control-plane.yaml` 的 image tag。
  - **worker 线（v2.15 起 tag pin）**：无 manifest（#110），期望态 = CP env `CONTROL_PLANE_WORKER_IMAGE_TAG`。worker 镜像内容变更（Dockerfile.codex-worker / supervisord.conf / worker-package*）或 CP 侧供给代码变更时，**同 PR 把该 env 预引到 v-next**——tag 随 merge + release-retag 即可用，**digest 回填环节消灭**（旧 digest 流的「retag 后才能从 CI 产物抄 64 位 digest、手抄易截断、回填要等下一个发布 PR」三个痛点一并消除）。不可变性由纪律保证：tag 仅 CI 写入、**严禁复用**（复用 + IfNotPresent 会静默拉到旧镜像）。
  - 共同 SOP：发布 PR 内预引 next tag → merge → main CI 绿 → `git tag` 打在 merge commit → release-retag（零重建）→ VPS apply。
- 定版打 tag 前置条件：tag 指向的 commit 其 main CI 须已完成（CI 会把该 commit 的 `sha-<short>` 镜像复制为 `baseline-*` tag，零重建；main CI 未跑完或产物缺失时 tag run 显式失败）。
- **worker 镜像升级路径（v2.15 起 tag pin；manifests 已删 #110，无 manifest tag 可 bump）**：worker image 的期望态真源是 control-plane 的 env `CONTROL_PLANE_WORKER_IMAGE_TAG`（共享发布 tag `baseline-vX.Y`，启动即校验形态）。正确入口 = 改镜像相关内容（Dockerfile.codex-worker / supervisord.conf / worker-package*）或 CP 侧供给代码 → **发布 PR 内把 env 预引到 next tag（如 `baseline-v2.16`）并提交** → merge（CI 构建出该 commit 镜像）→ 打同名 `baseline-vX.Y` tag（release-retag，零重建）→ VPS `kubectl -n agents apply -f deploy/platform/control-plane.yaml`（CP 随 Recreate 重启；host 回滚形态则是改 cp-env.sh 后重启进程）→ 60s reconcile 按期望态自动 rollout worker（生效信号 = pod 换血 + runtime instance id 变化）。**反模式：`kubectl set image` / `kubectl edit` 直接改集群镜像**——reconcile 下一轮按 env 期望态修回（live 实测：手动 rollout 白做一轮还误判超时失败）。同理 `kubectl scale` 改副本数也会被 released⇒0 / running⇒1 对拍修回（#117）。
  > 历史（digest pin 时代，v2.14 及以前）：期望态 env 为 `CONTROL_PLANE_WORKER_IMAGE_DIGEST`，tag 打完后需从 CI run 产物复制权威 64 位 digest 再回填 manifest（手抄日志易截断，live 踩过）——回填必须随下一个发布 PR 提交。该环节已随 tag pin 退役，事故形态（截断 digest 被启动校验拒收）一并消灭。
