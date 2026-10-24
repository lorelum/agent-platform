# ADR 0031: OMP 原生双 YAML 采用 Secret-backed 模板与实例快照

- **状态**：Accepted（Issue #321 已确认设计）
- **日期**：2026-10-24
- **决策者**：维护者
- **关联**：[Issue #321](https://github.com/lorelum/agent-platform/issues/321)、ADR 0018、0024、0025、0026、0029、0030
- **取代**：部分取代 ADR 0029 的首轮仅 Codex 范围，以及 ADR 0025 对 OMP 原生登录数据库的普通卷限制；不修改历史正文

## 背景

### 问题

OMP 以原生 `config.yml` 和 `models.yml` 管理设置、角色、模型及 provider 凭据。把它转换成平台专属模型结构会丢失注释、未知字段与原生语义；直接持久化整个 `.omp` 又会让平台模型密钥进入普通 PVC。共享模板自动推送也不能代表某实例接受的配置版本。

### 约束与决策驱动

- CP 只拥有运维资源和显式配置应用，不拥有会话治理或客户端状态。
- 模型 key/header 值的唯一持久真源是集群 Secret；SQLite、ConfigMap、日志及普通 PVC 不存这些值。
- 模板保存不广播；创建、显式整组更新及显式应用均固定接受时的内容。
- 默认常驻组合为公共基座、Codex 与 OMP 独立资产；既有实例不会因候选、模板或 CP 升级而自动安装 OMP。

## 考虑的选项

### 选项 A：原生文档、脱敏登记与 Secret-backed 实例快照

- 原文档保留原生结构；平台登记脱敏视图，Secret 保存凭据；每实例拥有独立快照 Secret。
- 优点：原生兼容、版本固定、保留未知字段，不复制平台密钥到普通数据卷。
- 代价：跨 SQLite/Secret 的受理需要先写 Secret、事务接受及失败回滚；缺 Secret 必须失败而不是重新解析模板。
- 回退：保留原 Secret、DB 与 PVC 一致性备份，不能单独回退模板或二进制冒充配置恢复。

### 选项 B：平台专属模型/角色结构，启动时生成 YAML

- 优点：表单与校验集中，结构简单。
- 缺点：原生未知字段、注释和新版本设置会被平台转换丢失；形成另一套模型配置协议。
- 迁移：需持续维护双向转换与版本兼容；不采用。

### 选项 C：共享模板直接挂载并持久化完整 `.omp`

- 优点：资源少、原生文件无需拆分。
- 缺点：模板修改隐式影响实例；原生目录可能把平台模型 key 复制到普通卷，无法证明实例实际采用版本。
- 迁移：需审计并清理普通卷凭据副本；不采用。

## 决策

采用选项 A。`internal/agents/omp` 拥有原生 YAML、凭据识别、直连发现及应用结果；`internal/ompconfig` 编排模板 Secret 与脱敏存储；公共 resident/K8s 层只处理组合、资源与投影。

1. 模板 CRUD 默认脱敏，凭据显式查看、复制、编辑和含凭据导出仅对已鉴权管理员开放，响应 `no-store`。删除被实例引用的模板返回冲突；purge 不删除共享模板。
2. 创建/更新接受时先固定实例 `models.yml` Secret 和确切字节哈希，再提交脱敏快照。幂等重放先判断已接受操作，不覆盖 Secret。首次供给、恢复、释放/唤醒只使用已接受快照；实例 Secret 缺失、归属错误或哈希不符失败关闭。
3. 一个只读 projected volume 挂到 `/etc/omp-config`，合并 ConfigMap `config.yml` 和实例 Secret `models.yml`；原生路径是链接，不使用 `subPath`，不整体挂载原生目录，不把密钥复制到 PVC。
4. 仅持久化 OMP 的 `agent.db`、`history.db`、`stats.db`、数据库旁文件、sessions、blobs、memories 和 custom-session-files。数据库链接落到同一普通状态目录以保留 SQLite sidecar。用户在原生界面自行登录而写入 `agent.db` 的凭据是明确接受的例外，不是平台模型 key 的持久化路径。
5. 显式应用沿用 ADR 0030：确认两文件哈希、刷新当前本地 daemon 的 OMP provider/cwd 目录、复查并原生 reload 目标顶层会话，分别返回文件、目录与逐会话结果。公共算法归 `workers/ops-runtime/src/paseo`，Codex/OMP wrapper 只保留原生差异。不存在共享 Paseo/Pod 重启、会话登记、排队、重放、自动换模或跨 host 操作。
6. 已存组合在重启/恢复时不改变。Codex-only 实例只有在显式整组更新选择 `ompConfigId` 时才加装 OMP；已有 OMP 实例更新保留所存 agent 集合。不提供独立安装/卸载 API、UI 或状态机。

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

默认新建需选择 OMP 初始配置；老实例显式维护更新后才增加 OMP 资产与状态卷。完整候选必须包含本次交付的三镜像并通过组合冒烟。模板、实例 Secret、普通 PVC 以及 Paseo 身份分别备份；缺原资源不生成新资源冒充恢复。回退先核对 DB 迁移及数据格式兼容性。

## 何时重新评估

- 上游改变双文件位置、凭据布局、数据库路径或原生 reload 协议。
- OMP 开始把平台注入的模型 key/header 写入普通数据库或会话文件。
- 出现 Secret/DB 受理窗口造成的实际不一致，现有失败关闭与人工恢复不足。
- 需要跨 daemon 协调或自动续跑；这些必须另行决策，不在本 ADR 扩展。

## 证据与关联

- [HTTP 契约](../../openapi/openapi.yaml)、[IPC 契约](../../ipc/ipc.schema.json)
- [原生配置模块](../../internal/agents/omp)、[模板服务](../../internal/ompconfig)
- [资产与构建](../../agents/codex/resident/README.md)、[普通数据边界](../acceptance/resident-data-retention.md)
- [ADR 0030](./0030-targeted-codex-catalog-reload.md)、[OMP 18.12.6](https://github.com/can1357/oh-my-pi/tree/v18.12.6)
