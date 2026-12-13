# Review 输出格式与校准正反例

## 一、输出格式

普通 Markdown，直奔结论与核心问题，控制篇幅：

- **默认不贴代码片段、diff 摘录或流程图**，用 `file:line` 与符号名定位；仅在纯文字说不清微妙语义差异或并发时序时，最多贴 1–3 行关键语句。
- **不复述 PR 已改内容，不列“已核查通过项”或维度打分表**；空组省略。
- **依据融进问题句，验证按需附带**：不单开“依据”“验证”固定子项，只在需要补特定回归用例或非显而易见的验证步骤时顺手写半句。

```markdown
## 结论
<1–2 句：总体判断（可合 / 修复后可合 / 阻断）+ 最高级别问题数与最关键风险。>

## must-fix
1. **<一句话标题>**（`<file>:<line>`｜正确性修复）
   - **问题**：<触发条件 → 具体后果，顺带点出违背的契约/不变量>
   - **修法**：<直接改什么；如需补回归，一句话写清要锁住的输入与结果>

## should-fix
- `<file>:<line>`（纯收敛）：<删什么、留什么，确认对外行为不变>。

## needs-discussion / defer
- <1 句说清分歧或边界扩展及建议去向>。

## 未覆盖
<1 行列出未跑检查、不可见跨仓对端或未验证平台路径；无则省略。>
```

- **0 finding 时**：写 `未发现必须修改的问题。` + 1–2 句简明交代覆盖的关键边界、实跑检查及未覆盖盲区；不写空泛的“总体良好”。

---

## 二、本仓校准正反例

- **越权与失败清理（必报 `must-fix`）**：列表查询先分页再过滤 owner，或失败回滚分支直接按名删除 Secret 未确认归属本次未受理创建 → 必报，讲清翻页越权或并发重试误删已生效资源。相反，未列清全部入口前不直接把共享鉴权 helper 判为“冗余”。
- **契约与运行资产红线（必报 `must-fix`）**：改 `control-plane.yaml` 漏跑 `web` `gen:api`；`workers/ops-runtime` 新增测试漏登记进 `package.json` `test` 脚本，或写入 `console.log` 污染 stdout → 必报。相反，只改 `gateway.yaml` 不应要求跑 `web` `gen:api`。
- **测试价值校准（既抓假覆盖，也防过度测试）**：
  - 报缺口与红线：在 `internal/controlplane/adapters/kubernetes` 内修竞态 bug 却用自造恒成功 stub 代替 client-go fake clientset，或只断言 `err == nil` 没断言原对象被保留 → 报 `must-fix`；在 `internal/controlplane/adapters/kubernetes` 树外直接 import `k8s.io/client-go/kubernetes/fake` 会挂 CI `check-k8s-imports.sh` → 同样报 `must-fix`（改走端口或 `k8stest`）。
  - 报过度：为几行小改新建全套 CRUD/等价异常矩阵、写源码文本或私有调用次序断言、或只为测试强加生产 interface → 报 `should-fix`（指明删什么、留哪个有效用例）。
  - 禁误报：仅因复用已有 `*_test.go` 未建新文件就笼统要求“补全边界与集成测试”，或仅因并发/恢复测试行数较长就报过度测试 → 禁报。
