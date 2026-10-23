# ADR 0030: Codex catalog 采用定向目录刷新与原生 reload

- **状态**：Accepted
- **日期**：2026-10-23
- **决策者**：项目维护者
- **关联**：[#322](https://github.com/lorelum/agent-platform/issues/322)、[#321](https://github.com/lorelum/agent-platform/issues/321)
- **部分取代**：ADR 0023 的共享 Paseo 重启、模型目录单一成功判据及对应 IPC；ADR 0029 §6 的共享重启激活路径。保留失败不重建、原生会话归属、目录所有权、稳定身份和资源生命周期边界；不改写旧 ADR。

## 背景

共享 daemon 重启影响同环境的所有 provider。维护者确认允许显式应用中断目标 Codex turn，但不要求中断其他 provider。Paseo 0.7.2 的 reload 曾因 active writer 失败，不能把新版验证套用到旧锁版。#322 已验证 Paseo 0.12.0 与 Codex 0.153.4 的定向 reload 可保留上下文与显式模型，并重新读取 provider URL。

## 考虑的选项

1. 保留共享重启：代码少，但影响全部交互，不能满足目标范围约束。
2. 只刷新目录、由用户手动 reload：无逐项失败处理，但不能交付显式“应用并重载”的完整行为。
3. **目标 daemon/provider 的目录刷新与原生 reload**：使用本次操作的临时目标集合，报告各阶段结果；接受中断、部分失败及已约定的并发限制，采用。

## 决策

- 固定稳定 Paseo CLI/client 0.12.0 和完整依赖锁。Codex 仍固定 0.153.4；共享基座是唯一 Paseo 升级路径，不实现 #321 的 OMP 功能。
- 保留 HTTP 202、resident 已有容器锁、ConfigMap 投射和审计回读。worker 只连 `127.0.0.1:6767`，继承既有认证环境，不使用跨 host 聚合 API。
- 文件 SHA-256 到位后，完整分页、按 ID 去重枚举目标 daemon 的顶层 Codex。原生目录排除后台 workspace，专属操作再排除归档、internal、`paseo.parent-agent-id` 标记。按 `/workspace` 和匹配会话 cwd 刷新 `providers=['codex']`，再查询原生模型 ID 集合确认；无会话也必须刷新 `/workspace`。
- reload 前重新完整枚举可见范围，并逐项复查 ID、provider、归档、internal、parent label、cwd 和 workspace。然后调用原生 `refreshAgent`；不检测 idle、不排队、不换模、不重放 turn。集合只存在本次调用内存中，审计保存操作结果，不成为 CP 会话登记。
- 原生 reload 会 unarchive。用户在应用期间不并发创建、删除或归档；复查跳过已知变化，不承诺原子快照或消除最后一次复查后的竞争。不为此新增锁、队列或上游依赖。
- 新 IPC `agent/refresh-codex-catalog` 返回文件、枚举、各 cwd 目录、逐会话结果。旧 `agent/apply-codex-catalog` 注册与共享重启函数删除，不保留兼容分支。独立 method 防止新 CP 在旧 worker 上先执行共享重启再拒绝旧结果。
- 文件等待 120s，原生操作总预算 110s、单项最多 30s，CP IPC 预算 260s。超时/断线不代表操作未发生，不自动重试原生 reload；其余已确认结果保留。原生明确拒绝报告失败，无法确认报告 unknown；后续会话仍在预算内处理。
- HTTP 从结构化审计推导 activated / partial / failed / unknown。历史共享重启记录没有新证据，呈现 unknown，不伪造逐项成功。ack 不是推理可用；模型目录确认不保证历史 catalog 每个元数据字段都已覆盖。

## 理由

复用原生 provider 发现与 reload、现有受理/审计机制，避免共享进程副作用。原生会话状态仍由 Paseo/Codex 所有；一次受限运维操作不引入 CP 会话治理。结构化结果让空集合、部分失败、超时和真实成功可区分。

## 代价 / 风险

- 目标 turn 可能中断；reload 保留显式模型，不替用户选择新的默认模型。
- 尚无 rollout 的空 Codex 会话可能被原生 reload 拒绝。本地真实 smoke 观察到 `no rollout found`；逐项失败不阻止其他目标，不以重建或伪造成功掩盖。
- 大集合可能耗尽本次预算，未执行项和未知项明确返回，用户核对后显式重试。
- 升级暂停激活，升级匹配 CP/UI 和共享 worker 基座后再开放；实例组合通过既有显式更新流程采用。新 CP/旧 worker、旧 CP/新 worker 的不同 method 均拒绝，不自动重建。不得用更早仍含 destructive fallback 的 CP 回退开放激活。
- 回退先关闭激活入口，再成套恢复匹配 CP/UI/worker；旧机制会重新扩大中断范围，须由维护者明确接受。无 DB schema 迁移，无生产发布动作。

## 何时重新评估

上游改变目录过滤、分页、reload/unarchive 或错误语义；真实目标集合持续超过有界预算；出现必须原子处理并发归档的需求时，另行对齐，不默默扩大本次保证。

