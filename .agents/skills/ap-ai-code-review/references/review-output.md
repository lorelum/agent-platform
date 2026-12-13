# Review 输出格式与校准正反例

## 一、输出格式

普通 Markdown，聚焦结论与具体问题，不凑无意义的维度打分表。

```markdown
## 结论
<2–4 句：审查对象、总体判断（可合 / 修复后可合 / 阻断）、最高级别问题数与最关键风险。>

## Findings

### must-fix
#### [F1] <一句话标题>
- 位置：`<file>:<line>`
- 依据：<AGENTS.md / 契约路径 / issue 验收 / 现有代码不变量>
- 问题：<触发条件 + 真实故障路径与后果，引用实际代码>
- 修法：<具体到函数/字段/模块；标明：正确性修复 / 纯收敛 / 边界扩展>
- 验证：<能证明修复的最小命令或场景；如需补测，指明现有覆盖漏掉的具体回归与最小断言>

### should-fix
#### [F2] <一句话标题>
- 位置：`<file>:<line>`
- 依据：<issue 验收 / 既有能力路径>
- 问题与修法：<过度类写明：删什么 / 留什么 / 对外行为是否不变；标明纯收敛>
- 验证：<确认删减后行为不变的最小命令>

### needs-discussion / defer
- <一两句说清边界/分歧及建议去向>

## 未覆盖
<没跑的检查、不可见的跨仓对端、本地未验证的平台/集群路径；没有则省略。>
```

- **空组不写**。
- **0 finding 时**：写 `未发现必须修改的问题。` + 1–2 句简明交代实际覆盖的文件/关键边界、跑过的检查及未覆盖盲区；不写空泛的“总体良好”或凑维度表。

---

## 二、本仓校准正反例

- **越权与失败清理（必报 `must-fix`）**：列表查询先分页再过滤 owner，或失败回滚分支直接按名删除 Secret 未确认归属本次未受理创建 → 必报，讲清翻页越权或并发重试误删已生效资源。相反，未列清全部入口前不直接把共享鉴权 helper 判为“冗余”。
- **契约与运行资产红线（必报 `must-fix`）**：改 `control-plane.yaml` 漏跑 `web` `gen:api`；`workers/ops-runtime` 新增测试漏登记进 `package.json` `test` 脚本，或写入 `console.log` 污染 stdout → 必报。相反，只改 `gateway.yaml` 不应要求跑 `web` `gen:api`。
- **测试价值校准（既抓假覆盖，也防过度测试）**：
  - 报缺口与红线：在 `internal/controlplane/adapters/kubernetes` 内修竞态 bug 却用自造恒成功 stub 代替 client-go fake clientset，或只断言 `err == nil` 没断言原对象被保留 → 报 `must-fix`；在 `internal/controlplane/adapters/kubernetes` 树外直接 import `k8s.io/client-go/kubernetes/fake` 会挂 CI `check-k8s-imports.sh` → 同样报 `must-fix`（改走端口或 `k8stest`）。
  - 报过度：为几行小改新建全套 CRUD/等价异常矩阵、写源码文本或私有调用次序断言、或只为测试强加生产 interface → 报 `should-fix`（指明删什么、留哪个有效用例）。
  - 禁误报：仅因复用已有 `*_test.go` 未建新文件就笼统要求“补全边界与集成测试”，或仅因并发/恢复测试行数较长就报过度测试 → 禁报。
