---
name: ap-ai-code-review
description: 审查 AgentPlatform 的 PR、commit 或工作区 diff，以仓库证据定位真缺陷、安全/契约/恢复风险、过度设计与测试膨胀，并守住必要保护边界。
---

# ap-ai-code-review

只报**能用仓库真源、契约或当前代码证明**的问题。目标两头兼顾且主次分明：**既要死守正确性、安全、事务与契约红线，也要坚决抓出本次引入的过度设计、过度防御和测试膨胀**——不以行数或评分衡量质量。

## 一、审查流程

1. **定基线**：PR 通过 `gh pr view <N> --repo lorelum/agent-platform --json baseRefName,headRefOid` 与 `gh pr diff <N> --repo lorelum/agent-platform` 确认真实差异；工作区分别检查已提交、暂存、未暂存与相关未跟踪文件；仅有 patch 时标明可见范围。先读关联 issue 的验收与已接受结论。
2. **沿调用链读上下文**：沿改动追实际调用方、数据流与消费方；跨进程/跨边界先查 `docs/architecture/README.md` 定位协议两端。库或工具行为有争议查 lockfile 与官方文档，不靠记忆。
3. **按风险取证（保持工作区只读）**：选能证实或证伪具体故障的最小检查（受影响包 Go test/vet、CI 边界脚本 `check-k8s-imports.sh`/`check-image-inputs.sh`），不默认全量或启动服务。默认不改代码/生成物：核对 `web/src/api/types.ts` 漂移时用 `openapi-typescript` 输出到系统临时文件再 diff（不就地覆写）；TS 侧优先跑 `npm run typecheck`，避免 `npm test` 写脏构建产物或受跟踪文件。未跑的检查如实记入未覆盖。
4. **按 A → B → C 审查**，输出前参照 `references/review-output.md` 整理结论并校准 findings。默认不改代码，除非用户要求。

## 二、审查内容

### A. 正确性、高危边界与红线（`must-fix` 来源）

- **真 bug**：竞态、越界、资源泄漏、静默吞错，或包装上游错误漏用 `%w` 导致错误链/哨兵身份丢失。
- **高危业务与系统不变量**（diff 触及时必须沿代码核实）：
  - **权限与多租户隔离**：查询是否先按 owner 过滤再分页；详情、写入、原生操作与受理事务是否校验同 owner；管理 Bearer 与个人上下文是否混用；未映射旧资源是否误归管理员。
  - **事务、并发锁与失败清理**：是否拆散单库原子受理事务、绕过唯一环境操作锁或另建平行锁/后台 reconciler；Secret/K8s 与 DB 非分布式事务下，失败清理是否可能误删已受理或非本次创建的资源。
  - **状态分层与恢复/更新语义**：是否混淆已保存/已受理/文件到位/Reload ACK/原生采用或 running/装配完成/模型可用；普通恢复（`release/wake`、Pod 替换、orphan adopt）是否误读最新模板/候选覆盖原快照或补空卷/新身份；显式更新首次受理是否未复核候选与修订、或已受理重放是否追随新候选。
- **契约与消费者漂移**：对照 `docs/architecture/README.md` 契约表逐端核对协议、实现与消费方（跨仓对端不可见时写明已确认的本侧偏差与待证实的对端风险）。仅修改 `contracts/http/control-plane.yaml` 时须核对 `web/src/api/types.ts` 零漂移。
- **密钥与部署基线红线**：密钥值入库/测试/文档/日志（发现泄露立即停止并告知轮换）；`deploy/baseline/` 修改缺少回归安排；手改生成物或将 `workers/ops-runtime/dist` 纳入提交。
- **CI 边界与运行资产红线**：Go 依赖反转（domain→adapters / native→HTTP·SQLite·client-go / CP→gateway·workerbridge 服务端）；`internal/controlplane/adapters/kubernetes` 树外直接 import `k8s.io/*`（含测试，挂 `scripts/check-k8s-imports.sh`）；违反 `scripts/check-image-inputs.sh`（如 `cmd/llm-gateway` 跨依赖、`internal/workercontract` 回引服务实现或 Dockerfile `COPY` 越界）；`workers/ops-runtime` 的 `console.log` 污染 stdout 或新增测试漏登记进 `package.json` 的 `test` 脚本；`cmd/worker-bridge` 非 Linux 环境下跳过平台专属路径却宣称已验。
- **关键测试缺口**：先查已有覆盖，只有能指出**具体输入/状态、合理故障路径、可观察后果及现有测试为何抓不到**时才报缺口；同样严抓恒真断言和 mock 回声冒充覆盖。仅因“未新增测试文件”或覆盖率低不报 finding。无格式/lint finding。

### B. 范围、过度设计与测试膨胀（`should-fix` 主要来源）

围绕本次实质新增判断当前必要性，确有维护成本且证据充分时报告，不琐碎凑数：

| 类型 | 典型信号 |
|---|---|
| 过度实现 | diff 混入 issue 验收未要求的功能、顺手重构或 drive-by 修改（应拆出） |
| 过度设计 | 单实现的 interface、wrapper、Manager/Factory；单值配置项；“为未来”的扩展点；与已有 helper 重复的新 helper；新增无当前验收/已观察风险支撑的状态、后台循环、队列、锁或外部协调 |
| 过度防御 | 内部可信调用链重复校验/解析；catch 后返回假默认值；不可能状态分支；嵌套重试；无观测失败支撑的降级路径 |
| 冗余注释 | 复述代码；变更历史；issue 编号流水账；TODO 占位 |
| 过度测试 | 同一路径等价变体、跨层重复断言；测接线/转发、mock 回声、源码文本、私有次序、无契约意义的常量/文案；以“没抛错/非空/长度增加”冒充覆盖；为小改建大套无必要 mock/fixture/helper 或只为测试改造生产抽象 |

建议须区分**纯收敛、正确性修复、能力/恢复边界扩展**：
- 过度类必须写明**删掉什么、保留什么、对外行为是否不变**；能删一整类层/分支的优先报，不堆命名/风格小评论。
- 删测建议指出具体冗余或无效断言，以及保留哪个用例仍能保护该行为；只锁偶然细节的测试建议删除，不改写成另一种实现细节锁定。
- 能力/恢复边界扩展归 `needs-discussion` 或 `defer`，不伪装成小收尾；可选优化默认不报。

### C. 减法边界（防误伤）

- 不要求删 `AGENTS.md` 明文保护：typed error、fail-closed、外部超时与重试上限、SQL 参数化、关键安全/并发/恢复回归测试。测试比功能代码长只是检查信号，不是 finding；必要并发/恢复测试较长仍保留。
- 共享 guard、鉴权、迁移或恢复逻辑看似冗余时，先列清全部调用方与入口，确认每个信任边界仍有保护再判冗余；删掉必要保护是 `must-fix`。
- 本次未引入的存量问题放范围外，不计 findings，不扩成存量清理。

## 三、分级与硬约束

- `must-fix`：真 bug、越权、事务/锁/清理破坏、红线、契约破坏、吞错、现有覆盖抓不到的关键重大回归缺口、CI 必挂。
- `should-fix`：本次引入的过度实现/设计/防御/测试（B 类），证据充分、收益明确。
- `needs-discussion`：改变范围/契约/边界/验收的问题；多方案取舍；按 `ap-adr` 应新建独立 ADR 或修订现有 ADR 但未同步的重大边界变化。
- `defer`：有价值但超出本次变更，建议另开 issue。
- `not-applicable`：**仅用于评估或回应他人 review 评论**，主动代码审查不输出。

准入门槛与精简输出分离：**入围前必须核实仓库依据（禁“业界惯例”）、触发条件与具体后果**，说不出来就不报；输出按 `references/review-output.md` 紧缩表达，只给 `file:line`、核心问题、直接修法（标明纯收敛 / 正确性修复 / 边界扩展），默认不贴代码片段，仅在需补特定回归或非常规验证时附一句话验证要求。

## 边界

不接 CI/bot，不自动阻塞合并；只有用户要求或具体风险需要时针对受影响文件复查，不设修复后再审批回环。公开审查结论自包含，不引用私有内网域名、生产节点名、私有仓库直链或内部文档/工单编号。
