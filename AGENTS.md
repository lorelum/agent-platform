# AGENTS.md

编码前先确定状态由谁保存、请求跨越哪条契约，以及从哪一侧能观察到结果。项目介绍和本地启动见 [README](README.md)，完整目录和数据流见[架构地图](docs/architecture/README.md)。

## 职责与改动入口

| 要修改的行为 | 入口与边界 |
| --- | --- |
| 常驻环境创建、释放、唤醒或更新 | `internal/controlplane/environment/` 拥有生命周期和固定镜像组合。`internal/controlplane/usecase/` 协调跨域操作，Kubernetes 适配器落实资源变更。 |
| 配置、Skills、MCP 与 Plugin 的应用 | `internal/controlplane/assembly/` 保存来源、接受内容和应用事实。`internal/controlplane/native/` 解释原生格式。分别验证文件交付、运行时加载和实际采用。 |
| 普通原生会话 | Paseo Central 管理 Host 和客户端交互。`cmd/worker-bridge/`、`internal/workerbridge/` 负责 Worker 一侧的受认证连接与原生进程，共享定义在 `internal/workercontract/`。 |
| 常驻 Worker 上的 AP 自定义会话和 Agent Run | `internal/controlplane/agentrun/` 管理 conversation、每轮 Run 和有序记录。Central 展示会话，Worker 保存独立 SDK 上下文。启动回执丢失时查询原 Run，避免重复发送 prompt。 |
| 独立临时 Pod 执行 | `internal/controlplane/execution/` 管理准入、签名协议、输入和交付。Pi 镜像及 wrapper 在 `agents/pi/execution/`。 |
| 模型代理与网关管理 | `cmd/llm-gateway/` 和 `internal/gateway/`。网关数据面、管理面和执行入口各有鉴权边界。 |

`cmd/control-plane/` 装配 Go 服务和依赖。本地无 Kubernetes 配置时可运行 HTTP/DB。常驻基座在 `workers/resident/`，专属资产在 `agents/{codex,omp}/resident/`，TS 运维命令由 `workers/ops-runtime/` 在 Worker 内执行。

## 契约与验证

| 改动 | 同步与验证 |
| --- | --- |
| 控制台 HTTP API | 改 [CP OpenAPI](contracts/http/control-plane.yaml) 和处理器，在 `web/` 运行 `npm ci && npm run gen:api`，提交生成的 `src/api/types.ts` 并核对调用方。网关使用[独立契约](contracts/http/gateway.yaml)。 |
| Go ↔ TS 运维 IPC | 对照 [WorkerOps schema](contracts/ipc/worker-ops.schema.json) 修改两端，在 `workers/ops-runtime/` 运行 `npm ci && npm test`。测试清单由包的 `test` 脚本维护。 |
| Paseo Central ↔ Worker bridge | 核对 [bridge 协议与兼容样例](contracts/worker-bridge/v2/) 和[工作区读取协议](contracts/worker-bridge/workspace-read/v1/protocol.md)。协议变化须同时说明 Central 与 Worker 的版本配对、授权角色和目标 Pod 身份。 |
| Agent Run 与 Paseo 续聊 | 分别对照 [CP ↔ Worker 协议](contracts/agent-run/v1/protocol.md) 和 [Central ↔ AP 会话契约](contracts/agent-run/v1/paseo.md)。覆盖 Pod 身份、回执丢失、重复请求和同一会话的历史恢复等受影响行为。 |
| 常驻镜像或原生启动链 | 用实际三镜像执行 `python3 workers/resident/test/image-smoke.py BASE CODEX OMP`，参数依次为基座、Codex 和 OMP 资产镜像。身份风险改动另覆盖 `--identity`。 |
| Go 领域、Web 或 Pi wrapper | Go 先测改动包，全量入口为 `go build ./cmd/...`、`go vet ./...`、`go test -race ./...`；涉及依赖或 Dockerfile 输入时运行 `bash scripts/check-k8s-imports.sh` 与 `bash scripts/check-image-inputs.sh`。Web 在 `web/` 运行 `npm ci && npm test && npm run build`。Pi 在 `agents/pi/execution/` 运行 `npm ci --ignore-scripts && npm test`。 |

已发布的 SQLite 迁移按原样保留，schema 变化追加[迁移文件](internal/controlplane/adapters/sqlite/migrations/)。从受影响的旧 schema 准备有代表性的数据，用生产迁移路径打开副本，断言升级后仍能读到正确的资源、归属或历史。涉及卷和 Secret 时，分别说明恢复边界。[控制面存储升级与恢复](docs/operations/storage-upgrades.md)

## CI 与交付

- 从最新 `origin/main` 切 `feat/`、`fix/`、`docs/` 或 `chore/` 分支。一个 issue 一个 PR，使用 Conventional Commits。API、部署和架构行为变更先在 issue 对齐。
- 先开 draft，Ready 后核对适用任务（合并门禁以单一必填检查 `PR acceptance` 为准；纯文档变更快速通过门禁，仍由维护者检查链接和命令）。保留 fork 隔离，外部 fork PR 始终运行在 GitHub 托管只读 runner，绝不触碰自托管 runner。任务与路径过滤以 [CI](.github/workflows/ci.yml) 为准。
- PR 分开判定镜像重建和组合冒烟。未变的常驻资产仅可复用已验证 PR base 的 digest，基线无法确认时从 checkout 构建，已解析镜像拉取失败即失败。身份和深度插件回归分别由相关路径触发。
- main 为发布的三镜像组合取得核心验证证据，插件风险改动还要求深度回归证据。证明复用要求验证范围及输入匹配。新的 `baseline-vX.Y` 标签触发发布，发布 CI 只复用同一提交的成功 main 证明。缺少有效证明时完整复跑，损坏或不匹配的证明按运维手册停止交付。
- 仅 Paseo Central 在输入未变且前序镜像缺失时可回看第一父链上构建目录树相同的成功 main 提交。此例外不适用于常驻镜像或证明；托管机 Actions 缓存由 main 写、PR 只读。见[镜像复用与发布证明](docs/operations/resident-and-paseo.md#常驻镜像-ci-与发布证明)。
- CP 和网关通过外部 GitOps 仓库与 Flux（或独立集群静态清单）更新。管理员登记 `resident-candidate.json` 后，新环境可以选择该候选，已有实例由显式整组更新切换。详见[运维手册](docs/operations/ops-runbook.md)。

## 执行约束：最小充分

尊重工作区已有改动，只交付当前任务的文件和行为。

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
- 行为测试用真 fake：断言 k8s client / IPC 真实行为时用官方 fake 实现（`k8s.io/*` 与 client-go fake clientset 仅允许在 `internal/controlplane/adapters/kubernetes` 树内导入，上层经端口或 `k8stest` 测试），不手写恒成功 stub
- 密钥不入库（见红线）：token/key 走 env/Secret，日志不打

## 代码规则（agent-runtime TS）

- `strict: true`；不靠 `as` 逃逸类型（用窄化/判别联合）
- NDJSON IPC 纪律：**任何 console.log 污染 stdout（破坏 IPC）——日志走 stderr**
- 代码风格随 TS 生态惯例

## 红线

- **密钥仅存集群 Secret**：模型 key/中转站 key/token 值不入代码/测试/文档/manifests/日志；仓库只留占位模板（`*.example`）；轮换 = 集群侧 live patch（零 PR）。引用（`$ENV_VAR`）与值区分
- 不跑任何 publish 类命令（发版走 CI）；不手动 docker push 公共 registry
- `deploy/baseline/` 既有 manifests 是已验证基线，改动需回归安排；不"顺手"改
- 生成物由工具更新。CP HTTP 类型随契约一起提交，由 `verify` 校验漂移。`workers/ops-runtime/dist` 仅用于本地构建与测试。
- **配置与示例脱敏**：代码、测试、文档、Issue 与 PR 中的地址、主机与身份示例统一使用标准占位符（如 `example.internal`、`203.0.113.x`），不写入真实环境域名、IP、宿主机名、个人身份信息或外部受限链接；贴入命令输出或排障日志前先脱敏
- 不提交与当前变更无关的临时脚本、`.bak` 或本地构建产物
