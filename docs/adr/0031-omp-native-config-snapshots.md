# ADR 0031: OMP 原生双 YAML 采用 Secret-backed 模板与实例快照

- **状态**：Accepted

## 背景

### 问题

OMP 以原生 `config.yml` 和 `models.yml` 管理设置、角色、模型及 provider 凭据。把它转换成平台专属模型结构会丢失注释、未知字段与原生语义；直接持久化整个 `.omp` 又会让平台模型密钥进入普通 PVC。共享模板自动推送也不能代表某实例接受的配置版本。

### 约束与决策驱动

- CP 只拥有运维资源和显式配置应用，不拥有会话治理或客户端状态。
- 模型 key/header 值的唯一持久真源是集群 Secret；SQLite、ConfigMap、日志及普通 PVC 不存这些值。
- 模板保存不广播；创建及独立配置应用固定接受时的内容，镜像版本更新保留原实例快照。
- 默认常驻组合为公共基座、Codex 与 OMP 独立资产；既有实例不会因候选、模板或 CP 升级而自动安装 OMP。

## 替代方案与取舍

| 方案 | 收益 | 代价与结论 |
|---|---|---|
| 平台结构化模型/角色配置 | 可做统一表单和跨 agent 抽象 | 无法无损表达原生未知字段、注释及演进语义 |
| 整个 OMP HOME 持久化 | 原生读写直接 | 平台模型 key/header 与普通数据库、历史和备份混存 |
| 所有实例直接追随共享模板 | 维护一个当前值 | 模板编辑隐式改变实例，无法复现已接受配置或可靠恢复 |
| 原生双 YAML + Secret-backed 实例快照 | 保留原生表达和显式接受边界 | 采用；需维护脱敏、哈希、引用守卫及跨 Secret/DB 的受理顺序 |

## 决策

`internal/controlplane/native/omp` 拥有原生 YAML、凭据识别、直连发现及应用结果；`internal/controlplane/assembly/agentconfig` 拥有模板与快照政策，controlplane/usecase 协调跨域受理，environment/Kubernetes 只处理固定组合、资源与准备后的投影。

1. 模板 CRUD 默认脱敏，凭据显式查看、复制、编辑和含凭据导出仅对已鉴权管理员开放，响应 `no-store`。删除被实例引用的模板返回冲突；purge 不删除共享模板。
2. 创建和独立配置应用受理时先固定实例 `models.yml` Secret 和确切字节哈希，再提交脱敏快照。幂等重放先判断已接受操作，不覆盖 Secret。镜像版本更新、首次供给、恢复、释放/唤醒只使用已接受快照；实例 Secret 缺失、归属错误或哈希不符失败关闭。
3. 一个只读 projected volume 挂到 `/etc/omp-config`，合并 ConfigMap `config.yml` 和实例 Secret `models.yml`；原生路径是链接，不使用 `subPath`，不整体挂载原生目录，不把密钥复制到 PVC。
4. 仅持久化 OMP 的 `agent.db`、`history.db`、`stats.db`、数据库旁文件、sessions、blobs、memories 和 custom-session-files。数据库链接落到同一普通状态目录以保留 SQLite sidecar。用户在原生界面自行登录而写入 `agent.db` 的凭据是明确接受的例外，不是平台模型 key 的持久化路径。
5. 显式应用沿用 ADR 0030：确认两文件哈希、经 Central 定向刷新该 Worker 的 OMP provider/cwd 目录、复查并原生 reload 目标顶层会话，分别返回文件、目录与逐会话结果。公共算法归 `workers/ops-runtime/src/paseo`，Codex/OMP wrapper 只保留原生差异。不存在替换 Pod、重启 Central、会话登记、排队、重放、自动换模或跨 host 操作。
6. Agent 集合在创建时确定，版本更新不能增删 OMP 或选择配置。Codex-only 实例不提供原地加装；已有 OMP 实例通过独立配置应用显式采用模板，不把配置采用混入镜像更新。保留已受理更新的固定目标与 OMP 快照供恢复使用，不提供独立安装/卸载 API、UI 或状态机。

## 理由

原生文档是唯一可无损覆盖 OMP 设置的格式；凭据和值分离满足平台密钥边界，实例快照避免模板与已接受操作之间的竞态。定向 reload 复用既有实际会话机制，不把 CP 变成会话服务。

## 代价 / 风险

### 正向影响

- 模板可复用，应用可追溯，重建不受之后模板修改影响。
- 新资产独立构建，运行内容仍按完整组合固定，不形成组件独立升级。

### 负向影响与接受的风险

- 文件/目录确认不等于模型推理成功；逐项 reload 可部分失败，且会中断目标 turn，不自动续跑。
- 原生登录凭据的数据库例外要求普通卷备份受访问控制；不扩大到平台管理的模型 key/header。
- Secret 与 DB 不是分布式事务；受理顺序与回滚降低窗口，但崩溃恢复仍需核对保存的快照和 Secret，不以当前模板修补。

### 迁移 / 运营影响

新建选中 OMP 时需选择初始配置；已有实例不通过维护更新增加 OMP 资产或状态卷。完整候选必须包含本次交付的三镜像并通过组合冒烟。模板、已接受实例 Secret、普通 PVC 以及 Paseo 身份分别备份；停止加装支持不清除已有快照或数据，缺原资源不生成新资源冒充恢复。回退先核对 DB 迁移及数据格式兼容性。

## 证据与关联

- [HTTP 契约](../../contracts/http/control-plane.yaml)、[IPC 契约](../../contracts/ipc/worker-ops.schema.json)
- [原生配置模块](../../internal/controlplane/native/omp)、[模板服务](../../internal/controlplane/assembly/agentconfig)
- [资产与构建](../../workers/resident/README.md)、[数据保留边界](../operations/resident-and-paseo.md#常驻环境数据保留边界)
- [ADR 0030](./0030-targeted-codex-catalog-reload.md)（OMP 锁定版本见 `agents/omp/resident/package.json`）

## 重新评估条件

原生版本改变敏感字段、文件加载或数据库路径时，需要同时核对 Secret 分离和普通状态边界。若实际出现无法以原生文档表达的平台需求，再评估结构化能力；不因希望表单统一就改写原生格式或扩大 PVC 持久化。
