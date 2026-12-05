# AgentPlatform

自托管 Agent 运行平台：Go 控制面负责 Kubernetes worker 资源生命周期、配置和运维；常驻会话交互统一经 Paseo（含电脑端）访问 agent。入口为集群私有内网域 `*.agent.internal.lorelum.com`（RKE2 / ADR 0015），模型流量经集群内网关与中转接入。

## 布局

```
cmd/control-plane/     Go 进程入口与依赖 wiring
cmd/llm-gateway/       独立模型网关入口
internal/controlplane/ 薄跨领域用例协调
internal/accounts/    平台本地账号、认证与撤销规则
internal/environment/ 常驻生命周期、固定组合、资源身份与唯一对拍
internal/assembly/    agentconfig、skills、instructions、connections、mcp、plugins 的来源与应用事实
internal/execution/   临时执行准入、运行、签名协议与交付
internal/gateway/     独立网关内核及三类入口
internal/native/      codex、omp、pi、paseo 原生语义
internal/adapters/    httpapi、sqlite、kubernetes、workerops、github、gatewayclient、registry
internal/image/       共享镜像值语义
internal/settings/    进程启动配置（fail-closed）
workers/resident/     公共常驻基座、初始化、supervisor 与组合冒烟
workers/ops-runtime/  公共 TS 受限运维执行端
agents/*/resident/    Codex/OMP 独立程序资产、专属依赖与导出
agents/pi/execution/  Pi 镜像、launcher/wrapper、依赖与测试
contracts/http/       控制面与网关 HTTP 契约唯一源
contracts/ipc/        Go↔TS 运维 IPC 契约唯一源
web/src/features/     环境、装配、执行、网关、运行资产及本地账号功能
docs/architecture/    当前链路、职责和状态所有权
docs/operations/      运维步骤；docs/adr 为设计依据，docs/acceptance 为验收方法与有限测量证据
deploy/               CP/网关镜像、bootstrap 与基线参照；静态期望态归 infra-gitops
```

## 架构

```
React 运维控制台 → Go control-plane → Kubernetes worker 生命周期
                              │ TCP NDJSON IPC :4600
                              ▼
                      TS worker 运维 runtime
                        ├─ 已认证 IPC 通道诊断
                        ├─ 目标本地 Paseo 原生连接（paseo/client.ts）
                        └─ Codex 文件确认、按 cwd 刷新目录、顶层会话原生 reload
Paseo 客户端 ─────→ Paseo daemon → 原生 agent 会话（worker PVC 保存历史）
```

CP 不登记、不启动、不恢复 thread/turn/session。wake 只恢复已有 worker 的算力，异步 `released→creating→running`；running 表示 Kubernetes 就绪及运维 IPC 握手成功，不保证原生交互健康。`agent/status` 仅报告已认证 IPC 连接。catalog「应用并重载」是一次受限运维操作，不重启共享 Paseo/Pod、不自动换模或重放 turn；各阶段及逐会话结果分别报告，失败/未知不重建。操作期间不要并发创建、删除或归档会话；边界与升级/回退见 [ADR 0030](docs/adr/0030-targeted-codex-catalog-reload.md)。会话治理退出见 [ADR 0018](docs/adr/0018-retire-cp-sessions.md)。

设计依据见 [ADR 0033](docs/adr/0033-domain-ownership-and-controlplane.md)；当前链路与所有权见[架构地图](docs/architecture/README.md)。

配置所有权：assembly 能力拥有来源、接受内容及应用事实；native 模块拥有原生格式和加载语义；controlplane 协调跨域受理和效果；environment 拥有唯一资源生命周期；Kubernetes 只投射准备后的内容。原生模块不接收整个持久化对象，SQLite 仅实现持久化与必要事务。文件、目录、Reload、采用分别取证，不用健康或资源 running 代表装配完成。

### Skills 内容库与显式注入

- 控制台 **Skills** 支持主动选择的本地文件夹、ZIP/tgz 和公共 GitHub 仓库。先识别 `SKILL.md`，再选择候选及独立安装目录；完整保存 `references/`、`scripts/`、`assets/` 等普通文件，不执行脚本或安装依赖。GitHub 导入固定识别时的 commit，不跟随分支后台更新。
- Skill 的 ID 与安装目录创建后不变；显示名可以修改。重新导入必须明确选择旧 ID 才更新其当前内容，同名不会自动合并。模板引用 ID，只提供当前成员选择；保存内容或模板不会改变任何已有 worker。
- 创建环境时可选首次模板，预览并确认固定内容；不选则不注入。首次写入在资源 running 后独立记账，失败不改变资源 running。失联或 CP 重启后的 dispatched/unknown 不自动重发；仅以 worker 持久完成回执核账，不以当前文件反推完成，也不覆盖后来 Pod 内的修改。
- 环境详情支持「仅注入」和「注入并 Reload」。确认覆盖/删除范围、内容摘要及模板版本后才受理；实际提交时重新校验。替换会清空相应安装目录里的 Pod 自改/新增文件；空模板只删除平台原责任目录，不碰无关目录。失败和未知目录仍保留责任，须再次显式预览处理。
- 共享内容位于独立 `worker-content` PVC 的 `/var/lib/worker-content/skills`，原生入口为 `~/.agents/skills`。新环境自动获得卷；老环境必须显式完整组合更新才能添加，普通 reconcile 不悄悄增加卷。原卷丢失直接失败，不新建空卷冒充恢复；Pod 替换和 release/wake 不重新套模板，purge 才清理保留资源。
- Reload 复用本地 Paseo 原生会话刷新，分别报告发现、逐会话结果和不完整状态；不依赖 catalog 模型确认，不重启共享 daemon、不换模型、不重放 turn。文件写入成功或 Reload 成功均不保证模型实际采用 Skill。操作期间不要并发创建、删除、归档会话。
- 导入 HTTP 24 MiB，归档16 MiB，展开32 MiB/4096条目，单文件2 MiB；注入单包 gzip640 KiB、展开 JSON 8 MiB/1024文件，最终 IPC 仍限1 MiB。越限拒绝，不截断、分块或静默只取 `SKILL.md`。文件夹上传无法读取执行位，保存0644；归档保留普通执行位。勿导入凭据。

隔离的最终镜像验证：`python workers/resident/test/skills-smoke.py <base-image> <codex-assets-image> <omp-assets-image> [--context desktop-linux]`。需要 Go 与 Docker；脚本创建唯一标记的临时镜像、卷和容器并清理，只使用离线协议模型夹具，不验证真实 LLM 推理。覆盖实际 HTTP→认证 IPC→完整文件、原生工具读 helper、定向 Reload、分页/作用域、历史/模型保留及独立新容器的内容恢复。设计边界见 [ADR 0032](docs/adr/0032-skills-explicit-injection.md)。

### MCP 统一配置与显式应用

- 控制台 **MCP** 维护 stdio / Streamable HTTP 来源；环境创建后，在环境详情的 MCP 卡片里选择 Codex、OMP 或两者及完整 MCP 集合，按需开启 Reload，再确认应用。命令与参数数组、env、可选 cwd，或 URL 与 headers 分别录入；不提供 SSE、凭据申请、自动安装或原生第二真源。
- 保存、修改、停用或删除来源均不下发。显式操作替换所选 Agent 的平台 MCP 集合，空选择清除该集合；只按已记录名字移除，不扫描/采纳手工配置，不改其他 MCP、Agent 或 worker。重启、Pod 替换及 release/wake 使用已接受内容。
- env/header 值只持久化到集群 Secret，API 回读脱敏；原生敏感配置在内存卷，Codex PVC 仅保留不含平台 MCP 的基础配置。旧组合先显式整组更新到已经验证 `mcpVersion: "1"` 的基座与 Agent 资产，不能仅改声明。npx 随 Node 提供；uvx 由用户在 worker 安装，手工依赖和下载缓存没有新增恢复保证。
- 配置交付、逐会话 Reload、MCP 连接/工具注册及实际采用分别报告。锁定 Paseo API 不提供会话 MCP readiness，后三项保留 unknown；Reload ACK 不是 OMP 异步挂载完成。真实工具发现、只读调用与缺依赖失败须按[运维步骤](docs/operations/ops-runbook.md#mcp-来源与显式应用351)独立验证。

### 原生 Plugin 与 Hook

- 控制台 **Plugin** 是独立的平台来源与条目库，分 Codex / OMP 两个 tab。添加公共 GitHub Git 链接只读取原生 marketplace 清单并保存条目，不安装依赖、不执行插件、不修改 worker；点击条目“应用”并选择目标环境、确认后才进行用户级原生安装。删除库来源或条目不卸载 worker 插件。
- 常驻环境详情的“插件”tab 保留 MCP，另有带 Agent 标签的 **Plugin**、**Hook** 卡片；本 worker 内直接选择库条目应用或显式卸载，附带 Hook 自动发现，不复制 Skill/MCP/Hook 为平台资源，不提供独立 Hook 编辑器或首页 Hook 导航。Codex 使用原生 key/currentHash 审阅、信任与撤销，查看和取消不写入；OMP 动态注册与执行未知，无逐 Hook 信任控制。第三方代码以 worker 用户权限运行，非平台认证或沙箱。
- 变更新会话生效；普通状态复用 `codex-home` / `omp-state`，不增加卷，不整体持久化 `.omp`。原生操作成功但保存未确认显示 `partial`，传输结果不明显示 `unknown`；不自动重试或重放安装。恢复边界与定向冒烟见[运维步骤](docs/operations/ops-runbook.md#原生-pluginhook353)。



## 存储升级注意事项

迁移 8 删除未接线的空 `tasks` 表；若仍有数据需先备份、确认处置并显式清空。

迁移18曾为整组更新记录保存 `ompConfigId` 请求身份，已发布迁移不改写。当前版本更新只接受 revision 与 target，Agent 集合在创建时固定，OMP 配置走独立应用入口。历史受理记录按操作键、原 revision 和确切 target 只读重放，不重新选择配置或覆盖 Secret。回退前评估整个数据库版本与备份，不以在线降迁移代替恢复。

迁移19新增 Skills 当前内容、模板及每个环境的责任/最近一次操作/首次受理事实；不记录会话或内容历史。升级前备份数据库，回退需恢复匹配的数据库与 worker 版本，不能靠降迁移撤销已显式注入的文件。

迁移23新增 MCP 脱敏来源和实例接受/操作事实；对应敏感来源与实例快照仍只在 Secret。回退必须同时恢复匹配 DB、Secret、基座和 Agent 资产；不能通过降 schema 或覆盖普通配置把敏感值迁到 PVC。

迁移24新增平台 Plugin 来源与条目库，不记录 worker 安装期望态；迁移25保留已有来源 ID，并增加 Agent＋规范 URL 唯一约束。新建来源使用新的不透明 ID，删除重建不复用旧身份。升级前备份 DB；删除或回退库数据不会卸载已接受的原生插件，worker 卸载仍须单独显式执行。

迁移 `00010_retire_sessions.sql` 不可逆删除 CP 会话元数据，不触碰原生历史/PVC。升级与配套回退遵循 [运维手册](docs/operations/ops-runbook.md#ipc-v2-与会话退役升级窗口)，不能将旧 CP 直接连接新 schema。

## 命令

- Go 测试：`go test ./...`
- Go 构建：`go build ./cmd/...`
- 编排面冒烟：`go run ./cmd/control-plane`（env: CONTROL_PLANE_DB / CONTROL_PLANE_TOKEN）；首次登录前须[显式初始化管理员](docs/operations/ops-runbook.md#本地账号初始化恢复与-bearer-迁移386)，管理 Bearer 不再用于网页登录。
- TS 运维 runtime：`cd workers/ops-runtime && npm ci && npm test`（test 已先执行一次 TypeScript build，包含类型检查）；stdio 入口用例按 IPC 帧事件等待，冷启动计入单用例 10 秒总超时，子进程提前退出立即失败。
- 常驻组合冒烟：`python workers/resident/test/image-smoke.py <base-image> <codex-assets-image> <omp-assets-image>`。发布镜像直接验证 mTLS Bridge、Codex/OMP 原生启动与 IPC；本地 Paseo 协议夹具另行覆盖定向刷新、分页、多 cwd、部分失败及独立新容器恢复。两者都不验证真实推理。
  OMP 分页场景创建 201 条真实非目标会话，每批最多启动 4 个原生进程，检查后终止填充进程；验证跨页刷新与进程隔离，OMP 脚本总期限为 240 秒。
- 原生身份验证：为上述常驻组合冒烟添加 `--identity`，以离线 Paseo 协议夹具验证新身份、旧身份导入、只读挂载与重启/替换后的身份保留。夹具不属于发布镜像。
  夹具从锁文件安装 Paseo，依赖层可跨常驻镜像重建复用。更新常驻 Dockerfile 的 Node 基础镜像时须同步更新夹具 Dockerfile，以保持原生 npm 扩展兼容。
- Go worker IPC 验证：认证 TCP 的握手、连接代数、健康、断线与配置应用使用现有适配器测试；原生效果另由常驻组合冒烟验证。CP 不再启动或监督 Node 子进程。
  worker 的独立 stdio 诊断入口仍由 TS 测试覆盖；它不是 CP 启动依赖。TCP 在监听前加载并注册全部原生操作，hello 成功即通道就绪。
- 前端契约生成：`cd web && npm ci && npm run gen:api`
- 契约源：`contracts/http/control-plane.yaml`（CP HTTP，生成 web 类型）；`contracts/http/gateway.yaml`（独立网关）；`contracts/ipc/worker-ops.schema.json`（运维 IPC）。执行 Pod 签名协议仍归 `internal/execution/protocol`。

### 测试边界

规则、事务和状态机在所属领域保留强覆盖；HTTP/IPC 层保留鉴权、协议、错误映射及真实进程边界，不逐层重复底层业务矩阵。`agent/status` 由生产 runtime 入口测试覆盖，完整帧与增量帧超限均在认证后验证。

常规 HTTP server、SQLite 业务、编排与执行 service 夹具在测试进程内用生产迁移生成一次模板；HTTP 模板还包含固定管理员初始化。关闭 SQLite、完成 WAL checkpoint 后读取模板字节，每例写入自己的临时数据库并用生产 `sqlite.Open` 打开，不共享可写连接。迁移、空库、数据库重开及原生镜像链路仍使用真实建库/恢复路径；不跳过 race、鉴权或密码校验。未知/禁用账号使用的不可变伪校验 hash 只在进程内生成一次，账号服务仍绑定各自存储；实际密码比较保持相同 bcrypt 强度。

主题、像素、列表展示、开发路径默认值及同值更新的 `updated_at` 不设永久自动哨兵。编辑草稿、并发冲突、凭据隔离、迁移数据保留、资源归属和恢复保护仍保留；镜像与 native smoke 验证实际制品和原生进程，不由单元测试替代。

## CI

PR 转为 Ready 后执行完整 CI；草稿和纯文档跳过；编入 CP 的 `internal/**/SKILL.md` 是产品输入，不按文档跳过。`verify` 共用 checkout/Node，执行 Go/race、TS、按输入过滤的 Pi wrapper、契约漂移和 web 构建，再按镜像输入决定构建范围；tag 保持仅 Go/TS 验证与发布验收。Web 与 Go/TS 分支并行，Go build/vet/边界检查和 TS 安装/测试也并行；两路准备均成功、TS dist 已生成后才启动 Go race，任一路失败都不进入 race。

自托管 runner 复用 Go 本地缓存与固定 BuildKit state，回收目标见 [BuildKit 配置](.github/buildkitd.toml)（GC 目标不是硬磁盘配额）。CP/网关镜像使用 BuildKit cache mount 保留 Go 编译缓存，Go 测试源码不进入镜像上下文；测试仍从 checkout 执行。切回托管 runner 仍使用远端层缓存，但 cache mount 依赖 builder 本地 state；首次或缓存清空后仍会冷构建。

PR 未变化的常驻镜像仅复用该 PR base SHA 的成功 main CI 产物，并按解析出的 digest 拉取；基线无法验证或缺少 digest 时从当前源码构建，拉取失败不放行。任一常驻输入变化仍跑完整三镜像原生组合及身份验证；main/tag 完整冒烟不跳过，也不延长原生期限。

常驻原生 smoke 的 Plugins、Lark/GitHub、worker/recovery 三路并行，写入各自 role volumes 或共享卷内不同目录；各路内部的安装/恢复顺序不变。全部结束后才清理，任一路失败都不放行；不减少会话、分页、凭据或恢复场景。

## 部署

- control-plane 镜像：`deploy/platform/Dockerfile.control-plane`（静态 Go + 固定 gh 2.97.0 + distroless，生产默认 TCP；不携带 Node/agent-runtime）；网页登录临时材料仅用实际校验的内存目录，见 [GitHub 授权及迁移](./docs/operations/ops-runbook.md#github-网页授权与-worker-供给)。
- 本地开发：从仓库根运行 Go 控制面，使用独立 token/DB，不配置 Kubernetes 时 worker 运维不可用；无需 Node 或构建 TS runtime。`CONTROL_PLANE_NODE`、`CONTROL_PLANE_AGENT_RUNTIME`、`CONTROL_PLANE_RUNTIME_TRANSPORT` 已退役；配置 Kubernetes 后始终使用 worker TCP。
- Lark CLI：公共 worker 基座固定 1.0.99，创建时配置可选；外部 CLI 配置条目分别提供「注入」和「用户授权」：注入选择运行中环境，授权只选择引用该配置的环境、无引用时禁用。环境详情只展示应用和用户摘要。固定 worker Secret 与逐调用凭据引用使配置变更不修改 Pod 模板；GitHub 仍创建必选且固定绑定。默认 bot，appSecret 的持久真源为共享集群 Secret，完整专用原生认证材料按 ADR 0025 窄例外保留，见 [Lark 运维边界](./docs/operations/ops-runbook.md#lark-cli-应用接入与可选用户授权377)。代码/离线冒烟不代表生产接入、自然到期刷新或 Pod 恢复已验收。
- 基线部署见 [deploy/README.md](./deploy/README.md)

## Paseo 自定义 OMP Agent

在运行 Paseo daemon 的机器上准备插件。使用 Node.js 24、Bun 1.4 和 Paseo 0.17.4 或更新版本，在 `agents/omp/custom-agent` 运行 `npm ci --ignore-scripts` 和 `npm run prepare`。`prepare` 记录该机器的 Bun 运行入口路径。

用 Paseo 桌面客户端连接目标主机，在「设置 → 目标主机 → 插件」中开启插件。把插件在 **daemon 主机上**的绝对路径填入「插件来源」，点「安装插件」并确认 `ap-omp` 正在运行。Paseo 会通过该主机的现有连接加载客户端界面。插件以 daemon 的用户权限运行。

插件与 `agents/omp/resident` 的常驻镜像资产分开。`server/` 解析本机定义并适配 Paseo，`runtime/` 用 OMP SDK 装配与运行会话。若已经从旧 `agents/omp/resident/custom-agent` 路径安装，待会话空闲后将安装来源切换到新目录；仅重载旧来源不会切换路径。

把 [`agent.yml` 模板](./agents/omp/custom-agent/examples/agent.yml)复制到 daemon 主机的 `~/.ap-omp/agents/<id>/<revision>/`。填写与目录一致的 ID 和版本，选择原生 `models.yml` 中的模型，并在旁边创建指令文件。已有 `agent.yaml` 扩展名也可使用；两者同时存在时优先读取 `agent.yml`。

在目标主机的工作区点击「自定义 Agent」，从侧边菜单选定义版本。窄窗口可从工作区的「⋯」菜单打开。选择后直接进入新的聊天标签页。原生会话仍通过「新建 Agent」创建。

无法读取的定义会在选择器里显示对应的错误，其他版本仍可启动。安装项、装配文件和模型的可用性在打开会话时核对。

Paseo 0.17.4 的「+」菜单只能把插件入口作为面板标签页打开，不支持插件子菜单。因此定义选择器使用工作区操作菜单，不创建中间标签页。

会话空闲时可在输入框切换思考强度和权限模式。`permissionMode` 可设为 `always-ask`（默认，写入和执行前确认）、`write`（执行前确认）或 `yolo`（完全访问）。本机 OMP 的工具规则仍然生效。

`contextWindow` 可选，单位为 token。省略时沿用模型的上下文窗口，设置时可缩小本会话上限。输入框的上下文窗口显示 OMP 报告的用量和上限。

输入 `/compact` 手动调用 OMP 的上下文压缩；自动压缩继续遵循原生 `config.yml`。重新打开原 Paseo 会话即可继续，运行器使用该会话绑定的定义版本和 OMP 历史。`/assembly` 显示已装配的 Skill、启用的自定义工具和已连接的 MCP，不列出 `bash`、`read` 等原生工具。

`agent.yml` 直接选择原生工具 `read`、`write`、`edit`、`bash`；Skill、自定义工具和 MCP 通过 `~/.ap-omp/assembly/assembly.yml` 登记后按 ID 选择。`instructions` 的相对路径以 Agent 版本目录为基准。Skill 正文仅在被选中时加入系统指令；把 `SKILL.md` 和其辅助文件放在同一个目录。

输入 `/` 会列出当前会话的 Skill、自定义工具和 MCP 工具。`/skill-…` 接收任务描述。`/tool-…` 和 `/mcp-…` 只接收 JSON 对象，例如 `{"sku":"lamp"}`；空参数按 `{}` 处理。OMP 校验参数、按会话规则审批并直接执行。命令及已结束的工具结果保存在 OMP 历史中，用于重放 Paseo 时间线，与模型上下文分开。自然语言请求直接发到聊天。

自动和手动调用共用 OMP 的会话工具表。装配模块只把指定工具交给 OMP，命令不会自己连接 MCP 或执行模块。将来接入平台配置时，由平台提供经过环境授权的目录条目，Agent 版本仍按 ID 选用，运行时沿用同一条装配路径。

```yaml
# ~/.ap-omp/assembly/assembly.yml，由 daemon 主机管理员维护
skills:
  stock-card-v1:
    path: skill/stock-card-v1/SKILL.md
    files: [format.md]
customTools:
  render_report: tool/report-v1/index.ts
mcp:
  docs:
    from: omp-native
    server: company-docs
    # file: mcp.json  # 默认值；也可显式选择 .mcp.json
  local-helper:
    type: stdio
    command: node
    args: [mcp/local-helper/server.mjs]
    envFrom:
      HELPER_TOKEN: AP_OMP_HELPER_TOKEN
  remote:
    type: http
    url: https://docs.example.invalid/mcp
    headersFrom:
      Authorization: AP_OMP_DOCS_AUTHORIZATION
```

相对资产路径和显式 stdio `cwd` 以 `assembly.yml` 所在目录为基准；未指定 `cwd` 时也从该目录启动。已登记的路径可以指向外部资产。自定义工具模块使用 OMP SDK 的默认导出工厂，工具名须与目录 ID 一致。`headersFrom` 和 `envFrom` 填 daemon 环境变量名，HTTP `Authorization` 对应完整请求头值。

Skill 和自定义工具可用 `path` 加 `files` 声明影响行为的辅助文件，`files` 相对于入口文件所在目录。会话绑定入口内容、辅助文件的相对位置和内容。整组移动后仍可使用同一资产。原生 MCP 的连接参数也纳入绑定，已有环境变量和请求头的值可以轮换。

`omp-native` 只读取原生配置目录中指定文件的指定 `mcpServers` 条目，支持 stdio、HTTP、SSE 的连接配置。它独立于原生 OAuth 登录状态及其他 MCP 文件。Agent 以目录 ID 选择服务，并指定该服务 `tools/list` 返回的原始工具名。空清单有效。

装配资产缺失、内容与会话绑定不一致或加载失败时，插件停用受影响的 Skill 或工具，其余能力可以继续使用。一个 MCP 连接失败时停用该服务的工具，一个 MCP 工具未公布时只停用该工具。原因见打开会话时的时间线提示或 `/assembly`。恢复原资产后重新打开会话即可启用。首次打开时缺失的资产没有会话绑定，登记完成后可新开会话使用。

`agent.yml` 或系统指令改动仍需新建版本。旧插件只保存整份摘要，首次恢复必须通过原摘要校验，随后自动改用逐项绑定。迁移旧目录前，请先用新版插件打开要保留的会话。

装配清单控制 OMP 的调用边界。文件系统、网络和进程权限由运行环境控制。启用 `bash` 时，它仍可启动本机进程、访问可读文件或连接可达服务。要禁止从 shell 使用未授权的能力，需要通过独立身份或沙箱隔离工具代码和凭据，并限制网络访问。只给受信管理员保留 `assembly.yml` 和工具代码的写权限。Windows 可在原生 `config.yml` 中将 `shellPath` 指向 Git Bash。

关闭聊天界面或断开客户端连接时，daemon 继续当前轮。Paseo 归档和 daemon 关闭会结束运行器，结构化工具调用和普通轮次都遵循这个生命周期。重新打开可从已落盘的 OMP 历史续聊。独立执行需要明确任务 ID、审批等待、取消权限和副作用恢复语义，才能将执行交给独立进程。

每个会话使用独立的 Bun 运行器和选中的 MCP。运行器在 25 秒内未就绪时会关闭并报告错误。归档会等待 MCP 清理。若中断请求在 1 秒内未得到确认，插件会强制终止运行器，Linux worker 同时回收该运行器会话内的 stdio MCP 进程组。重开可从已落盘的历史继续。Paseo 请求重放时，插件从 OMP 会话文件恢复对话、工具和压缩记录。

打开工作区选择器时，插件为该工作区预热一个 Bun 进程。进程在用户选择版本后装配会话，未使用时在 15 秒后回收。创建会话时只刷新选中模型的 provider 目录。

模型和会话设置默认读取 daemon 主机上的 `~/.omp/agent/config.yml` 和 `models.yml`，并沿用该目录的 OMP 模型登录。可通过 daemon 进程的 `AP_OMP_NATIVE_DIR` 指定其他原生配置目录。自定义会话历史和模型缓存保存在 `~/.ap-omp`。发布新版时新建版本目录并递增 `revision`，原会话保存原版本及内容摘要。

### 常驻 OMP worker

`omp-assets` 随完整常驻镜像组合交付 `ap-omp`，目标 worker 默认从 `/opt/agents/omp/custom-agent` 加载，无需手动安装。已有的全局或单插件禁用设置会保留。若 Paseo 已配置其他待启用的插件，worker 不会自动打开全局开关，以免同时启动它们。

定义和装配分别放在现有 OMP PVC 的 `/var/lib/omp-state/ap-omp/agents/<id>/<revision>/` 和 `assembly/assembly.yml`。维护者交付受信工具及定义文件，发布新版时保留旧版本目录。自定义历史、blobs 和会话文件登记也保存在 `ap-omp/`，运行缓存与日志留在容器内。模型配置和登录沿用 worker 的原生 OMP 投影与数据库。MCP 登记使用 `from: omp-native`，引用环境已准入的投影服务 ID。stdio 环境值按字面传递，HTTP 凭据只发往配置端点的 origin。

回退前在同一个 Paseo Host 禁用 `ap-omp`，然后按完整镜像候选流程切换。保留 OMP 和 Paseo 的原 PVC 及 Paseo 身份 Secret。再次使用含插件的候选时，重新启用原安装即可访问保留的会话。

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。

## 常驻环境保留边界

工作区、普通配置与必要原生状态通过持久卷保留，敏感凭据以集群 Secret 为持久真源。平台必需工具来自镜像；非持久化路径的手装工具不保证跨容器替换或释放/唤醒保留。详见[常驻数据保留说明](docs/acceptance/resident-data-retention.md)。
