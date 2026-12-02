# ADR 0030: Codex catalog 采用定向目录刷新与原生 reload

- **状态**：Accepted

## 背景与约束

catalog 文件已经投影到位，并不意味着现有 Paseo daemon/provider 或会话读取了新内容。共享进程重启会扩大到其他 provider，依赖单页枚举、归档会话或后台子会话又可能漏操作或误操作。

需要在本地真实 daemon 上定向刷新目录、核对原生模型 ID，再 reload 目标顶层会话；不以“等待空闲”建立队列，也不自动换模或续跑用户 turn。

## 替代方案与取舍

- **只等文件哈希**：足以证明投影，不足以证明原生目录或已有会话采用。
- **重启共享 Paseo/Pod**：重新初始化范围大，会中断无关 agent 并可能丢失可写层。
- **只 reload 已知会话 ID**：操作少，却依赖陈旧集合，无法保证目录刷新及目标边界。
- **完整枚举、定向目录刷新、复查后原生 reload**：采用。保留有界阶段结果，接受原生竞态、目标 turn 中断和部分失败。

## 决策

- WorkerOps [依赖锁](../../workers/ops-runtime/package-lock.json) 固定 Paseo 客户端版本。Codex 从 `codex-assets` 交付，OMP 专属差异见 [ADR 0031](./0031-omp-native-config-snapshots.md)。
- 创建事务或显式激活受理时固定完整 `config.toml` 与 `model-catalog.json` 接受字节，绑定和内容一并保存；来源后续变化只影响下一次显式受理。恢复/组合更新不读取当前 profile，不用当前默认值回填缺失历史。激活链不在后台重新读取可变来源。
- 保留 HTTP 202、environment 操作锁、ConfigMap 投射和审计回读。WorkerOps 直连 Central 的集群内 Service，校验 Central 专用 TLS 证书，并提交所在实例的原 Host 和独立密码。CP 执行与桌面连接相同的实例准入。
- 文件 SHA-256 到位后，完整分页、按 ID 去重枚举目标 daemon 的顶层 Codex。原生目录排除后台 workspace，专属操作再排除归档、internal、`paseo.parent-agent-id` 标记。按 `/workspace` 和匹配会话 cwd 刷新 `providers=['codex']`，再查询原生模型 ID 集合确认；无会话也必须刷新 `/workspace`。
- reload 前重新完整枚举可见范围，并逐项复查 ID、provider、归档、internal、parent label、cwd 和 workspace。然后调用原生 `refreshAgent`；不检测 idle、不排队、不换模、不重放 turn。集合只存在本次调用内存中，审计保存操作结果，不成为 CP 会话登记。
- 原生 reload 会 unarchive。用户在应用期间不并发创建、删除或归档；复查跳过已知变化，不承诺原子快照或消除最后一次复查后的竞争。不为此新增锁、队列或上游依赖。
- IPC `agent/refresh-codex-catalog` 返回文件、枚举、各 cwd 目录、逐会话结果；不支持时拒绝，不调用共享重启方法。
- 文件等待 120s，原生操作总预算 110s、单项最多 30s，CP IPC 预算 260s。超时/断线不代表操作未发生，不自动重试原生 reload；其余已确认结果保留。原生明确拒绝报告失败，无法确认报告 unknown；后续会话仍在预算内处理。
- HTTP 从结构化审计推导 activated / partial / failed / unknown。缺少逐项证据的记录呈现 unknown，不伪造成功。ack 不是推理可用；模型目录确认不保证历史 catalog 每个元数据字段都已覆盖。

## 理由

复用原生 provider 发现与 reload、现有受理/审计机制，避免共享进程副作用。原生会话状态仍由 Paseo/Codex 所有；一次受限运维操作不引入 CP 会话治理。结构化结果让空集合、部分失败、超时和真实成功可区分。

## 代价 / 风险

- 目标 turn 可能中断；reload 保留显式模型，不替用户选择新的默认模型。
- 尚无 rollout 的空 Codex 会话可能被原生 reload 拒绝。本地真实 smoke 观察到 `no rollout found`；逐项失败不阻止其他目标，不以重建或伪造成功掩盖。
- 大集合可能耗尽本次预算，未执行项和未知项明确返回，用户核对后显式重试。
- 升级暂停激活，升级匹配 CP/UI 和共享 worker 基座后再开放；实例组合通过既有显式更新流程采用。新 CP/旧 worker、旧 CP/新 worker 的不同 method 均拒绝，不自动重建。不得用更早仍含 destructive fallback 的 CP 回退开放激活。
- 回退先关闭激活入口，再成套恢复匹配 CP/UI/worker；不能与含自动重建兜底的版本混用。接受字节涉及 DB 迁移；旧实例须显式核验原 ConfigMap 内容后导入，回退恢复配套升级前数据库，不让旧 CP 直接读取新 schema。
