# AGENTS.md

> AI 编码代理在本仓库的工作规则。人类协作流程见 [README.md](./README.md)。

## 项目

AgentPlatform：自托管 Agent 运行平台（K8s 集群上以容器运行 codex / pi 等 agent，控制面统一调度；现部署 RKE2，ADR 0015）。
当前职责（ADR 0018，部分取代 ADR 0001）：**Go 资源编排/运维面** + **TS worker 运维 runtime**；Paseo/原生客户端负责会话交互，CP 不拥有 thread/turn/session 治理。

## 布局

- `cmd/control-plane` — Go 入口及依赖 wiring；生产使用 worker 内 TCP IPC，本地 stdio 开发才启动 TS 子进程
- `cmd/llm-gateway` — Go LLM 网关入口（数据面 :8080 代理 + 执行入口 :8082（逐请求授权，ADR 0021）+ 管理面 :8081，ADR 0003）
- `internal/` — 四领域：environment（常驻生命周期/固定组合/资源恢复）、assembly（agentconfig/skills/instructions/connections）、execution、gateway；controlplane 组织跨域用例；native 隔离原生语义，adapters 实现 HTTP/SQLite/Kubernetes/IPC/GitHub/网关管理/OCI registry 通信；image/settings 保持小范围共享值与启动配置。职责依据 ADR 0033，现状地图见 `docs/architecture/README.md`
- `internal/execution/` — 临时执行领域（ADR 0020）：`pod/` 实现 inputs/collector 子命令、进程停止与文件收集；`protocol/` 定义 CP↔Pod 签名协议与客户端；`environment/` 管理任务环境登记与环境/运行时 digest 组合准入。执行组件仍复用 control-plane 二进制，不新增服务或兼容转发包。
- `workers/resident/` — 公共常驻基座、启动、supervisor、工具与组合冒烟；`agents/{codex,omp}/resident/` 只交付专属程序资产；`workers/ops-runtime/` 是公共 TS 受限运维执行端（独立 npm 包）
- `web/` — React 运维控制台；业务归 `src/features/{environments,assembly,executions,gateway,runtime-assets}`，真实共享 UI 归 shared，API 基础客户端及生成类型归 api
- `contracts/ipc/worker-ops.schema.json` — Go↔TS NDJSON JSON-RPC 契约唯一源
- `contracts/http/` — `control-plane.yaml` 是 web gen:api 唯一源；`gateway.yaml` 是独立网关管理契约，由 internal/gateway 测试核对
- `deploy/baseline/` — 密钥脚本、模板、基线配置参照与验证脚本（worker 镜像资产在 `agents/`）（**静态面（含网关线）已全部移库 infra-gitops `apps/prod/agents/`，ADR 0016；apply.sh 已退役**；worker 供给面已退役 #110）
- `agents/pi/execution/` — Pi agent 的运行时镜像、启动代码（wrapper）、依赖锁与测试（ADR 0020 决策 3）：自包含目录，Dockerfile 构建上下文即该目录；运行在任务容器内，与 `workers/ops-runtime/` 无关。测试：`cd agents/pi/execution && npm ci --ignore-scripts && npm test`，镜像冒烟 `node test/image-smoke.mjs`
- `docs/adr/` — 架构决策记录（Nygard 格式）
- `docs/architecture/` — 当前职责、链路与所有权；`docs/operations/` — 日常运维、升级与恢复手册
- `docs/acceptance/` — 里程碑集成验收记录（live 实测证据，过程留痕在对应 issue）

## 命令

- Go 测试：`go test ./...`；构建：`go build ./cmd/...`；vet：`go vet ./...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN / CONTROL_PLANE_LOG_LEVEL）
- TS 运维 runtime：`cd workers/ops-runtime && npm run typecheck` / `npm run build`（dist 产物不入库）
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约：`contracts/http/control-plane.yaml`（生成 `web/src/api/types.ts`）、`contracts/http/gateway.yaml`（独立网关、无生成物）、`contracts/ipc/worker-ops.schema.json`（运维 IPC）——移动或改动同步消费者与生成/校验路径；执行 Pod 签名协议留在 `internal/execution/protocol`

## CI（.github/workflows/ci.yml，ready 入口在 ci-ready.yml）

- **草稿 PR 不跑 CI**：PR 以 draft 打开时全部 job skipped；点 `Ready for review` 才跑——ready 事件由 `ci-ready.yml` 专属入口接住（ready 无 push diff，`ci.yml` 触发器级 paths-ignore 会按空 diff 吞掉整个 workflow，#195），按 PR 全量 diff 判 docs-only 后复用 `ci.yml` 跑全量。Ready 之后每次 push 自动重跑；转回草稿会取消在飞 run。分支先开 draft、做完再 Ready。
- **仅文档变更的 PR 跳过**（`paths-ignore`: `docs/**`、`**/*.md`）：push 侧整体跳过；ready 时刻只跑 `ci-ready.yml` 的 docs-only 判定 job（按分钟取整 1 分钟），不进全量。本仓库是 Free 私有库、**无 branch protection**：合并前全绿纯靠人守约定，docs-only PR 没有任何自动门禁兜底。
- **计费按 job 向上取整到分钟**（GitHub 托管 runner）：6 秒的 job 也记 1 分钟，同一 job 内加速不省额度——要省只能"减少 job 数"或"让 job 被跳过"。新增检查优先并进 `verify`。
- **job 结构**：`verify` 合并 Go build/vet/test-race、TS runtime、OpenAPI gen+drift、web build 与镜像变更判定；Pi wrapper 按输入过滤。通过后，PR 跑 `image-build`（no-push），main 跑 `push-ghcr`，tag 跑 `release-retag`。tag 的 `verify` 不跑路径过滤、web/契约生成或 Pi wrapper；原生组合与身份冒烟不删减。
- **执行面由 repo variable `CI_RUNNER` 决定**（#150）：全部 `runs-on` 都是 `${{ fromJSON(vars.CI_RUNNER || '["ubuntu-24.04"]') }}`（ci.yml 4 处 + ci-ready.yml 的 changes job 1 处）——变量未设置 = GitHub 托管机（默认态），设为 `["self-hosted","Linux","X64","ap-ci"]` = 自托管 runner（分钟不计费）。**切换与回滚都只改/删这个变量，零 PR**；逃生门必需，因为 runner 掉线时匹配不到标签的 job 是排队等待而不是失败。标签大小写照 runner 实报写（API 报 `Linux`/`X64`，不是文档示例的小写）。PR 侧 job 带 fork 守卫：fork 来源的 PR 不落自托管机（PR 代码 = 那台机器的等价 root）。
- **自托管缓存**：Go 保留版本校验，使用本机 module/build cache，不重复下载 Actions 缓存。PR/main 共用固定 BuildKit 名 `agent-platform-ci`，job 清理保留 state；`.github/buildkitd.toml` 设 GC 目标 20 GiB、保留 2 GiB、目标空闲 10 GiB（非硬磁盘配额）。托管机仍用临时 builder、Go/逐镜像 GHA 缓存；缓存丢失只影响耗时。
- **PR 常驻组合**：变化的镜像从当前 checkout 构建；未变化的仅在 PR base SHA 的 main push CI 成功后，从其 `sha-<short>` 解析 digest 并拉取。无成功记录、API 不可用或 digest 缺失就构建，不借更老基线或 `:main`；已解析 digest 的拉取失败直接使 job 失败。任一常驻输入变化仍执行完整组合与身份验收，main/tag 冒烟保持全量。
- **TS 测试文件清单唯一真源 = `workers/ops-runtime/package.json` 的 test 脚本**，CI 只调 `npm test`，不在 ci.yml 里硬编码文件列表（硬编码曾漏跑两个文件）。

## 执行约束：最小充分

共享细则见 `.agents/skills/references/project-conventions.md` §1、§7；本仓关键约束如下：

- 开工前短述复用能力、必要新增与不做项，小任务一句话即可，不新增审批或设计子任务。
- 新增持久化状态、配置、后台循环、队列、锁、接口/扩展点或外部协调，须指出哪项当前验收或已观察风险要求它，以及更简单替代为何不足；未来灵活性不是理由。
- 复杂度增长先减少机制、缩减非必要范围或复用，不默认补 guard、Manager 或拆文件，不以行数/评分优化；必要安全、一致性、恢复与 fail-closed 保护不删。已定方案与验收内自主收敛，超出方案/验收或契约变更才回报对齐。
- 审核意见先核实，分清纯收敛、正确性修复与能力/恢复边界扩展；扩展不能作为小收尾自动实现，可选优化默认不做。不每次自动 review，不设修复后再审批；审查按显式请求或具体行为风险选择。
- 验证匹配本次行为风险，小改不默认全量 build/test；用户明确跳过测试时如实说明未验证项，只报告当前 diff 实际验证，不把历史通过当最新通过。必要红线与生成物要求不变。

## 代码规则（Go）

- typed error：`fmt.Errorf` + `%w` wrap，不抛裸字符串；可失败操作显式 signalling，不静默吞错
- fail-closed：配置非法/依赖缺失启动即报错，不降级静默
- 新代码带测试（`*_test.go` 同目录）；修 bug 先写复现测试（先失败后通过）
- SQL 全参数化（无拼接注入）；外部调用带超时与重试上限
- 行为测试用真 fake：断言 k8s client / IPC 真实行为时用官方 fake 实现（client-go fake clientset 等），不手写恒成功 stub——#119 教训：自造 Provision stub 掩盖 create-only 落空（唤醒 Scale 1 不生效），live 才暴露
- 密钥不入库（见红线）：token/key 走 env/Secret，日志不打

## 代码规则（agent-runtime TS）

- `strict: true`；不靠 `as` 逃逸类型（用窄化/判别联合）
- NDJSON IPC 纪律：**任何 console.log 污染 stdout（破坏 IPC）——日志走 stderr**
- 代码风格随 TS 生态惯例

## Git

- 不直接提交 `main`；一律 PR；一个 issue 一个 PR（功能单元粒度，不按阶段拆）
- **发布链（ADR 0016 / #206）**：本仓发布 PR 不预引 manifest tag → merge → main CI 绿 → `git tag baseline-vX.Y` → CI release-retag 发布镜像（清单以 CI 为准）。CP/网关自身升级经 **infra-gitops bump PR**（只改对应 image tag；网关无变更可不 bump）→ merge → Flux rollout；worker 镜像期望态归 CP DB `framework_images`，tag 可拉取后通过 `/v1/framework-images/{framework}` 更新 → reconcile 滚动该框架 running worker、released 保持零副本。**不再新增/维护 per-framework image env**；首次升级先停 CP、备份并离线初始化 DB 映射，再部署清理旧 env 的 CP（操作见 `docs/operations/ops-runbook.md`）。tag 先、bump/映射更新后；严禁复用 tag（v2.14 及以前 digest pin 历史见 deploy/baseline/README）。
- 分支命名：`feat/<scope>-<简述>` / `fix/<scope>-<简述>` / `docs/<主题>` / `chore/<主题>`，从最新 `origin/main` 切出（与 project-conventions §6 / ap-pr-create 一致）
- Conventional Commits（`feat: ...` / `fix: ...` / `chore: ...` / `docs(adr): ...`）；PR 链接 issue
- 行为变更（API 契约/部署形态/架构）先 issue 对齐再实现

## 红线

- **密钥仅存集群 Secret**：模型 key/中转站 key/token 值不入代码/测试/文档/manifests/日志；仓库只留占位模板（`*.example`）；轮换 = 集群侧 live patch（零 PR）。引用（`$ENV_VAR`）与值区分
- 不跑任何 publish 类命令（发版走 CI）；不手动 docker push 公共 registry
- `deploy/baseline/` 既有 manifests 是已验证基线，改动需回归安排；不"顺手"改
- 生成物禁手改：workers/ops-runtime/dist 不入库（.gitignore）；OpenAPI 生成物 = `web/src/api/types.ts`（`cd web && npm run gen:api` 生成，提交入库），改 openapi.yaml 后必须重跑再提交，CI `preflight` job 校验漂移。agent-runtime 侧生成目标（零 import 的 src/generated/api.ts）已随 #183 移除——恢复须有真实消费方，不以「对称」为由
- 不提交与 issue 无关文件（临时脚本/.bak/构建产物）
