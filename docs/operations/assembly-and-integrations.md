# 装配与外部集成运维

本文汇总 OMP 配置、GitHub OAuth、Lark CLI、Skills、命名用户指令、MCP、原生 Plugin/Hook 与实例内公共资源库的运维操作、凭据边界与恢复约束。返回[运维总入口](ops-runbook.md)。

> **通用异步与状态分层规则**：手动注入 Skills/用户指令或应用 Codex/OMP/MCP 时，HTTP `202` 仅表示受理；文件交付、目录刷新、逐会话 Reload 与原生实际采用分别报告。超过 5 分钟无终态证据、传输中断或 CP 重启后记为 `unknown`，**禁止盲目自动重放**，应先回读当前状态核实。

---

## OMP 原生模板与显式应用

- 控制台「Agent 配置 / OMP」直接编辑原生 `config.yml` 与 `models.yml`（保留原文、注释与未知字段，拒绝非法 YAML 或多文档 YAML）。模型 key/header 仅写集群 Secret，默认读取脱敏；显式查看或含凭据导出走鉴权且 `no-store` 接口，导出文件按敏感资料保管，不存入工作区或普通卷。
- 清空 provider `apiKey` 会省略该字段并删除对应 Secret 值，不会自动改为 `auth: none`；若该模型需要认证，移除唯一凭据后原生目录刷新会如实失败。
- 保存模板不广播；在条目点击「应用」选择目标环境并确认后，仅当模型文件字节变化时更新实例 Secret，只读投影到位后经 Central 刷新该 Worker 的 OMP provider/cwd 并逐项 Reload 顶层空闲会话。
- 实例恢复使用原已接受快照及实例 Secret，缺失或哈希不符即失败关闭，不从后来修改的共享模板重建。被实例引用的模板不可删；`purge` 只删实例资源不删共享模板。

---

## GitHub 网页授权与 Worker 供给

- **授权方式**：在「外部 CLI → GitHub CLI」发起 GitHub CLI 原生 device flow（基础 scopes：`repo, read:org, gist`；组织审批与 SSO 须另验）。每次尝试在独立可写 tmpfs 目录运行固定 `gh`，尝试最长 15 分钟；浏览器只收到验证码与公开进度，不接触 `device_code` 或 token。
- **失败与未知处置**：取消须等子进程退出并清理 tmpfs 目录；`saving` 不可安全取消；`unconfirmed` 不保证写成功或原凭据未变，须回读尝试、核对 Secret 的 `UID/resourceVersion` 及「检查账号」结果，确认旧 CP 已退出后再显式重新授权。
- **固定关联与轮换**：每个平台用户一份 GitHub 配置，创建 Worker 时必选且创建后固定（不支持切换/断开）。同账号重新授权只更新共享 `<config-id>-oauth` Secret，不重建 Pod、不升级程序，也不允许跨数字账号替换原配置。受管 `gh`/Git HTTPS 每次直接读只读 Secret 投影，缺失即失败关闭。
- **验收命令**：验证控制面镜像的非 root、固定 `gh` 与真实 tmpfs 能力：
  ```bash
  CONTROL_PLANE_TEST_IMAGE=<本地镜像> go test ./deploy/platform -run TestControlPlaneImage -v
  ```
  离线镜像冒烟不替代真实 GitHub、SSO、仓库权限与集群投影验收。设计边界见 [ADR 0035](../adr/0035-external-connections-github-and-lark.md)。

---

## Lark CLI 应用接入与可选用户授权

- **固定交付**：受管 `lark-cli` 固定在公共基座镜像内，不在 CP 登录或运行时下载升级；候选需带已验证的 `larkVersion` 声明。
- **应用配置与热注入**：在「外部 CLI → Lark CLI」维护名称、不可变 `appId`/平台和只写 `appSecret`（真源为共享 `<config-id>-app` Secret）。创建环境时 Lark 可选；运行中通过条目「注入」（`PUT /v1/containers/{id}/lark`）热注入、切换或移除，CP 派生固定 `<worker-id>-lark` Secret 整目录只读挂 `/etc/platform-lark`（`0400`），不重建 Pod。共享密钥轮换逐个更新引用该配置的 Worker 并报告结果；解绑清空交付但不删 Secret；有引用时 DB 外键拒绝删除共享配置。
- **默认 bot 与可选用户授权**：原生配置默认 `defaultAs: bot`，用户身份需显式 `--as user`。通过条目「用户授权」为已引用该配置的 Worker 指定明确 scopes 执行原生登录，不经 CP/IPC 传递 token 或 `device_code`。取消/超时未确认记为 `interrupted-write-unconfirmed`，不自动重放或 logout。本地退出仅清理该 Worker 对应 profile，不保证撤销服务端全部授权。
- **敏感专用目录与恢复**：受管 CLI 将每份配置的原生认证固定在 `/var/lib/worker-content/lark/<config-id>/{config,data}`（`0700`/`0600`），含 `master.key` 与 DPoP/signer 等敏感材料。**含该目录的 `worker-content` 备份属于敏感备份，须加密并限制访问**；恢复须完整保留目录与权限，禁止重生成 `master.key` 或跨 Worker 搬运授权。设计边界见 [ADR 0035](../adr/0035-external-connections-github-and-lark.md) 与 [ADR 0025](../adr/0025-resident-data-and-assets.md)。

---

## Skills 内容库与显式注入

- 控制台「环境装配 → Skill」分别管理模板与 Skill 内容，支持本地文件夹、ZIP/tgz 和公共 GitHub 仓库（固定 commit，不后台跟随分支更新）。保存内容或模板不改变已有 Worker。
- **注入与覆盖规则**：选择模板并预览确认后执行「仅写入」或「写入并刷新空闲会话」。IPC v4 下，不同名目录保留、同名目录整体替换（覆盖其中本地修改）；不跨批删除旧目录。单包压缩上限 2 MiB、解压 8 MiB / 1024 文件 / 单文件 2 MiB，最终 IPC 帧小于 4 MiB。
- **回执与恢复**：首次装配与资源供给独立，失联或 CP 重启后的 `unknown` 仅凭持久完成回执核账，不自动重发。普通重启、Pod 替换与 `release/wake` 保留 `worker-content` 卷内已有文件，不重套最新模板。环境详情的「已有 Skill」实时读取实际共享目录中含 `SKILL.md` 的直接子目录，读取失败不伪造空列表。

---

## 命名用户指令与显式应用

- 控制台「环境装配 → 用户指令」保存 UTF-8 文本（上限 64 KiB），原生文件名固定为 `AGENTS.md`（Codex 落 `codex-home` PVC `/root/.codex/AGENTS.md`；OMP 链接到 `omp-state` `/var/lib/omp-state/instructions/AGENTS.md`）。不做变量替换、继承或拼接。
- 首次装配或运行中覆盖/清除均需先 preview 获取确认摘要，提交时在唯一环境操作锁内重验环境与内容 revision：锁忙或目标变更返回 `409 CONFLICT`（忙则等当前操作结束重试，内容变化须重新预览）。
- 覆盖替换原用户文件，保留 Codex `AGENTS.override.md`、项目指令与其他来源。选择刷新时仅尝试空闲未归档顶层会话，不中断忙碌或待审批任务。重启与恢复保留卷内文件，不回读最新库内容。

---

## MCP 来源与显式应用

- **敏感隔离**：控制台「MCP」维护 stdio 与 Streamable HTTP 来源（无 SSE），全部 `env`/`header` 均视为敏感值，仅保存在来源 Secret（`<source-id>-source`）与实例 Secret（`<worker-id>-mcp`），普通 DB/API 只存掩码且无明文导出。
- **只读投影与内存卷**：接受摘要经 ConfigMap `mcp-digest` 下发，敏感 JSON 经 `/etc/platform-mcp/<digest>.json` 只读投影（每次最多保留当前与上一次接受版本，避免 CP 在写 Secret 与提交 DB 之间崩溃丢失旧版）。原生敏感文件在 memory `emptyDir`（`/run/platform-mcp`）重建，Codex `config.toml` / OMP `mcp.json` 链接到此；PVC 上的 `.platform-mcp-base.*` 仅保留去除平台条目后的用户基底。**直接原地手改链接目标不会回写 PVC 基底，Pod 重建会恢复原基底**。
- **精确范围与字面值安全**：仅按成功写者记录的精确平台名字管理条目，拒绝覆盖或删除手工同名项；`GET /v1/containers/{id}/mcp/native` 提供脱敏只读回读，连接与工具采用不以文件到位或 Reload ACK 冒充。OMP 资产构建中的 `adapt-mcp.mjs` 为受管条目关闭 `${...}` / `!command` 展开，升级 OMP 时必须复核该边界。
- **恢复与组合要求**：运行中显式应用要求候选声明 `mcpVersion: "1"`；已接受 MCP 的环境不可降级到不支持的组合。恢复沿用已接受快照与实例 Secret，缺失或摘要不符失败关闭。

---

## 原生 Plugin 与 Hook

- 控制台「Plugin」维护 Codex / OMP 独立条目库（添加公共 Git 链接只读 marketplace 清单，不下载整仓、不安装依赖、不自动修改 Worker；删除库条目不卸载已装插件）。
- **安装、启停与更新**：按选定条目与目标运行中环境显式安装；同名来源指向不同地址或重复安装 ID 时拒绝覆盖。Codex 按原生市场更新（`plugin marketplace upgrade <name> --json`），OMP 按精确 user-scope ID 显式更新；操作前后回读原生状态，分别报告 `completed` / `partial` / `unknown`，不自动重放。
- **Hook 审阅与信任分离**：Codex Hook 严格区分启用开关与原生 `key/currentHash` 信任，查看与取消零写入，源码预览受限或省略时明确标记 `contentComplete=false`；OMP 仅展示声明与 Hook capability 发现的入口，不推测动态事件，不提供逐 Hook 信任开关。第三方代码以 Worker 用户权限运行，变更在新会话生效。
- **普通状态与定向验证**：Codex 原生状态复用 `codex-home`，OMP 逐项映射至 `omp-state`（不整体持久化 `.omp`）。定向离线插件冒烟命令：
  ```bash
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/plugins-http.test ./internal/controlplane/adapters/httpapi
  python3 workers/resident/test/image-smoke.py <base-image> <codex-assets-image> <omp-assets-image> \
    --plugins-only --http-test /tmp/plugins-http.test
  ```
  设计边界见 [ADR 0037](../adr/0037-mcp-and-native-plugin-governance.md)。

---

## 实例内公共资源库

- 管理员从个人库将 Skill、用户指令、MCP、Plugin 发布到对应主题页的「团队共享」（无独立公共中心），并可更新或下架；普通成员可只读查看、直接选用或复制到个人库。
- **凭据与不可变隔离**：公共 MCP 剥离所有原作者凭据值、Secret 引用和摘要，只保留需填写的 `env`/`header` 键，消费方选用或复制时绑定个人/目标实例 Secret。下架或替代后禁止新选用/复制，但保留已接受实例快照的原样恢复，不回读公共库也不暴露原作者私人资源。
- **能力前置**：独立 OMP npm、HTTPS JSON 市场与公共 Plugin 替换要求固定组合声明 `pluginInstallVersion: "2"`；公共 Plugin 确认绑定目标运行修订，锁内重验 `desired_revision` 变化即拒绝。
