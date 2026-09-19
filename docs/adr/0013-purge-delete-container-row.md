# ADR 0013: purge 真删容器行——deleting 从墓碑终态降为瞬态

- **状态**：Accepted（Issue #172 维护者拍板方案 A）
- **日期**：2026-09-20
- **决策者**：维护者（Issue #172）
- **关联**：Issue #117（墓碑设计源头）、Issue #134（墓碑配额侵蚀事故）、Issue #172（本决策与验收）、`internal/lifecycle/lifecycle.go`、`internal/storage/`、`openapi/openapi.yaml`
- **取代**：ADR 0006 决策点 4（deleting = 墓碑终态保留行）——仅此点；0006 其余决策点（状态机白名单、released 语义、唤醒、idle）不变

## 背景

### 问题

ADR 0006 将 purge 终态定为 deleting 墓碑行（保留 DB 行），live 运行后暴露两个持续伤害：

1. **唯一名单向收缩**：`containers.name TEXT NOT NULL UNIQUE`，墓碑行永久占用名字，purge 越多可用名越少，最终耗尽；
2. **行数无限累积**：reconciler 对 deleting 分支 no-op，墓碑无任何回收路径，列表持续膨胀（#134 已先暴露配额计数被侵蚀的症状）。

0006 当时保留墓碑的两条理由，逐条核对后不成立或可解：

- 「审计完整」——`audit_logs.target` 是纯字符串（`container:<id>`），不是 FK；硬删容器行后审计记录原样可查。
- 「历史会话 FK 依赖」——`sessions.container_id` FK 只阻止先删父行，按顺序先删 sessions 再删 containers 即可；且 sessions 行只是会话状态记录，真实内容在 worker PVC 中，而 purge 本身删除 PVC——保留下来的是内容已消失的孤儿状态行。

### 约束与决策驱动

- SQLite 单写者：列级 UNIQUE 约束无法就地修改，partial index 需重建表；
- `sessions.container_id` NOT NULL FK 且 `foreign_keys=ON`：删容器行必须连带处理 sessions 行；
- 墓碑只在 deleting 终态语义下产生；若删除即删行，则不存在需要回收的终态；
- 存量 deleting 墓碑行（终态语义下集群对象已确认删净）需要一次性清除。

## 考虑的选项

### 选项 A：保留墓碑 + partial unique index（名字只对非墓碑唯一）

- 方案：`CREATE UNIQUE INDEX ... ON containers(name) WHERE status != 'deleting'`，名字可复用。
- 优点：不删任何行，会话状态历史全保留。
- 缺点 / 风险：SQLite 去列级 UNIQUE 必须重建表（重迁移）；列表同名并存（墓碑 + 活跃）UI 与详情歧义；墓碑累积问题原样存在。
- 迁移与回退：重建 containers 表迁移，回退同样需重建。

### 选项 B：purge 真删行（选定）

- 方案：purge 在集群对象删净后，单事务先 `DELETE FROM sessions WHERE container_id` 再 `DELETE FROM containers`；deleting 降为瞬态（purge 执行中 / 失败残留），重入幂等补完 DB 收尾；存量墓碑随 migration 一次性清除（连带 sessions）。
- 优点：名字与幂等键自然释放；无终态墓碑即无累积；语义直观（真删除 = 删干净）；不动 FK、不重建表。
- 缺点 / 风险：容器删除后会话状态行随之消失（内容本已随 PVC 删除）；migration 不可逆。
- 迁移与回退：升级前快照 DB 可恢复；回退 = revert PR + 快照恢复。

### 选项 C：墓碑 TTL 定时回收

- 方案：保留墓碑设计，后台定期清理超龄 deleting 行。
- 缺点 / 风险：多一套定时机制与 TTL 配置；选项 B 落地后不存在终态墓碑，无物可回收。
- 迁移与回退：不采纳。

## 决策

1. **purge 终态 = 真删行**：对象删除确认（`DeleteWithPVCs` 两阶段归属校验）后，单事务先删 sessions 再删 containers 行；FK 结构不动（删除顺序在代码侧保证）。
2. **deleting 降为瞬态**：语义为「purge 执行中或失败残留」，保留在 status enum 与状态机白名单（`released→deleting`）中；对 deleting 残留行重入 purge 幂等补完 DB 收尾（对象在首次执行已删净）。
3. **审计与配额语义不变**：`audit_logs` 无 FK、append-only，容器历史审计永久可查；配额计数继续排除 deleting（瞬态窗口内集群对象已删，零占用——#134 语义）。
4. **存量墓碑随 migration 一次性清除**：deleting 终态语义下集群对象当年已确认删净，直接删行（连带 sessions）安全。
5. **不做的**：不加 sessions FK `ON DELETE CASCADE`（不重建表）；不引入 TTL / 定时清扫；不做 partial unique index。

## 理由

两条保留墓碑的理由一条本不成立（audit 非 FK）、一条可用删除顺序消解（FK 只约束顺序）；而墓碑的代价是唯一名单向收缩与无回收累积，均不可随时间自愈。选项 A 治名字不治累积且引入重建表与同名歧义；选项 C 在无终态墓碑后无意义。选项 B 以两条 DELETE 的事务成本同时消解两个伤害，且不触碰任何表结构。

## 代价 / 风险

### 正向影响

- 容器名与幂等键随 purge 释放，命名空间不再收缩；
- 列表与 DB 不再累积墓碑行；
- purge 语义与用户直觉一致（删除 = 记录消失，后续 GET 404）。

### 负向影响与接受的风险

- 容器删除后其会话状态行不可再查（接受：内容已随 PVC 删除，状态行是孤儿数据；当前无消费者）；
- migration 不可逆（缓解：升级前快照 DB 为运维惯例）。

### 迁移 / 运营影响

- 部署：含 DB migration 与镜像内容变更，manifest tag 同 PR bump；升级即清除存量墓碑；
- 前端：deleting 从「已删除」终态展示改为「删除中」瞬态展示；
- 契约：purge 端点描述文本同步（响应结构不变），status enum 不变。

## 何时重新评估

- 出现「查询已删容器历史会话」类需求（当前无消费者）——需重估 sessions 行保留策略；
- 存储引擎更换（如 Postgres）且倾向 FK `ON DELETE CASCADE` 声明式语义时。

## 证据与关联

- Issue #117（purge / 墓碑设计）、#134（墓碑配额侵蚀 live 事故）、#172（本决策实现与验收清单）
- `internal/lifecycle/lifecycle.go`（Purge）、`internal/storage/migrations/`、`openapi/openapi.yaml`（purgeContainer）
