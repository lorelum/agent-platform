---
name: ap-pr-create
description: 评估 AgentPlatform 分支的交付就绪度，或在用户要求交付时整理提交、生成清晰可核对的 PR 正文、创建/更新 Draft PR 并按需核对 CI。
---

# ap-pr-create

把已完成的改动整理成**范围单一、变更清晰、验收结果可核对**的 PR。本 skill 只做交付闸门与 GitHub 打包，不代替实现（`ap-code-imple`）或代码审查（`ap-ai-code-review`）。

## 一、先确认模式与范围

先区分用户要**就绪评估**（只报缺口，不执行提交/GitHub 写操作）还是**实际交付**。随后查看 `git status --short --untracked-files=all`、`git diff`、`git diff --cached` 和 `git diff origin/<base>...HEAD`，确认目标分支与关联 issue。

## 二、交付前 5 项闸门

1. **范围单一且干净**：每个改动都应属于标题声明的那一件事（“回滚本 PR 就该一并删掉”）。只 stage 属于本次交付的文件，严禁带入用户无关脏改动、临时脚本、`.bak` 或未入库产物（如 `workers/ops-runtime/dist`）；混入第二件事时先提醒拆分。
2. **分支与提交规范**：不在 `main` 上提交；默认 base 为 `main`，任务指定其他基线时核对最新基线。标题与主提交使用 Conventional Commits（`<type>(<scope>): <摘要>`，破坏性变更用 `!` 并写清受影响调用方）。
3. **契约、生成物与对齐依据**：改了对外契约、部署形态或架构须能追溯到 issue 结论（或已接受 ADR）。修改 `contracts/http/control-plane.yaml` 时确认 `web/src/api/types.ts` 已由 `npm run gen:api` 同步且本 PR 零漂移（首次改动尽量同提交，review 补修走新提交）；修改 `deploy/baseline/` 时写清回归安排。
4. **密钥与公开自包含**：检查本次 staged diff 无真实密钥值（只允许 Secret 名称、`*.example` 占位符和 `$ENV_VAR` 引用），发现泄露立即停止并告知用户轮换。PR 正文公开自包含，不写私有内网域名、生产节点名、私有仓库直链或内部文档/工单编号。
5. **验证证据真实**：只记录当前 diff 实际执行过的命令、场景与证据层级；不借用历史通过，用户跳过测试则如实写未验证与风险。不跑任何 publish 命令。

## 三、编写高信息密度 PR 正文

编写前读取 `references/pr-template.md`。**不要为了“短”把多模块改动和验收结果压成两三句模糊概括**，也不要复制逐文件 diff 流水账或整篇 issue 原文：

- **小 PR（单点修补）**：用紧凑结构讲清根因、修复、实跑验证与未覆盖项；
- **中大型 / 多模块 PR**：按职责/模块分组交代具体交付了什么、关键实现取舍与刻意没做什么，并把**实际验证结果逐条映射回 issue 验收项与证据层级**（本地单测 / fake / 镜像冒烟 / 真实环境 / 待现场验收）。

## 四、Git 与 GitHub 流程

1. 将正文写入仓库外系统临时文件（Windows PowerShell 可用 `Join-Path $env:TEMP "ap-pr-body.md"`），避免污染工作区。
2. **先查同分支 PR**：
   ```powershell
   gh pr list --head <branch> --base <base> --state all --repo lorelum/agent-platform --json number,url,state
   ```
   - 已有 `OPEN` PR → 复用并用 `gh pr edit <N> --title "<标题>" --body-file <临时文件>` 更新；
   - 无 `OPEN` 但有 `MERGED`/`CLOSED` → 停下与用户确认；
   - 无记录 → 走新建流程。
3. **提交、推送并创建 Draft PR**：
   - 有待提交改动时，执行 `git add <仅本次交付文件>`，看 `git diff --cached` 复核无误后 `git commit -m "<type>(<scope>): <摘要>"`；分支已提交干净则直接推送；
   - `git push -u origin <branch>`；
   - 非交互创建：`gh pr create --repo lorelum/agent-platform --base <base> --draft --title "<标题>" --body-file <临时文件>`；
   - 回应他人 review 意见一律用**新提交**，不 force-push 改写已被审历史。
4. **回读与清理**：用 `gh pr view <N> --repo lorelum/agent-platform --json title,url,state,isDraft,body` 核对渲染、issue 关联与无占位残留，删除临时文件。
5. **Ready 与 CI 核对**：默认保持 Draft 并提示下一步；仅当用户明确要求 Ready 或 PR 已为 Ready 时，执行 `gh pr ready <N> --repo lorelum/agent-platform`（如需要）。注意本仓 Draft→Ready 走 `ci-ready.yml` → `workflow_call ci.yml` 两段式触发，先确认针对当前 head SHA 的适用检查（`changes` 以及非 docs-only 时复用的 `verify` / 适用 `image-build`）已注册展开，再用 `gh pr checks <N> --repo lorelum/agent-platform --watch` 观察至终态。回报时明确区分：**通过 / docs-only 按条件跳过 / 缺少应跑检查 / 失败（读日志区分代码失败与 PR 常驻基线镜像拉取失败）**。

## 五、交付返回

返回：PR URL、当前状态（Draft / Ready）、关联 issue、实测验证与 CI 状态、以及未验证/需关注项。若中途阻断，明确说明停在哪一步及原因。不自行合并 PR。
