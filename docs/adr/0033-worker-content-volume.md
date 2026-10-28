# ADR 0033: 共享 worker 内容使用独立持久卷角色

- **状态**：Accepted（#334 已确认目录与恢复方向；实现及最终卷布局验证尚未完成）
- **日期**：2026-10-29
- **决策者**：项目维护者
- **关联**：#330、#334；ADR 0025、0029、0031、0032

## 背景

Codex 与 OMP 共享 skills，但现有卷分别承载 workspace、Codex、Paseo 和 OMP 状态，尚无共享 skills 持久挂载。将内容写进容器 HOME 可写层不能保证 Pod 替换后保留；借用 Codex 卷会令 OMP-only 环境依赖 Codex 存储。持久化整个 HOME 则扩大状态与凭据边界。

## 考虑的选项

### 选项 A：复用 workspace 或 agent 专属卷

不增加 PVC，但把平台共享内容混入项目工作区，或增加对某个 agent 的错误依赖。为保持既有目录与卷职责，不采用。

### 选项 B：环境共享内容卷，原生路径显式链接

新增一个普通内容卷角色，与已有 agent 状态卷并存，只建立当前功能需要的目录和原生链接。独立于 agent 选择，复用现有卷引用与恢复机制，采用。

## 决策

1. 新增 worker-content 持久卷角色，挂载到 /var/lib/worker-content；当前只保存 skills/ 和初始化所需最小持久回执。/root/.agents/skills 链接到该 worker 的可写持久 skills 目录，不链接平台不可变库，不禁止 Pod 本地修改。最终布局必须验证两个 agent 的实际辅助文件读取。
2. 角色引用接入现有供给、登记、恢复、保留、删除和孤儿识别，不另建内容卷控制器。恢复必须使用原卷及实际归属，缺失不得新建空卷或重注入模板冒充连续性。
3. 保留现有 workspace、Codex、Paseo、OMP 卷和 Secret 路径，不迁移或合卷；不持久化整个 HOME、.omp 或任意 rootfs。CP 内容库仍复用现有持久化，有限额的当前 skills 内容包和必要元数据先存 SQLite，不新增外部存储服务。
4. 旧 worker 接入通过现有完整组合的显式更新，选择包含运维能力和启动链接布局的候选，同时保存新卷角色；不在普通注入中偷偷替换 Pod，也不建设独立加卷框架。先告知组合变化、Pod 中断及可写层丢失，已有持久卷/身份继续保留。旧 rootfs skills 不承诺自动保留或扫描迁移。
5. 初始化完成后启动脚本只恢复必要链接，不读取平台最新模板或重铺 skills。release/wake 复用原内容；回执语义由 ADR 0032 定义，不因 creating 状态重新执行。

## 理由

一份环境级共享内容卷直接满足跨 Pod 的共享 skills 连续性，不强迫所有 agent 使用同一原生状态结构，也不为每种装配能力预建卷。链接保持原生发现路径和存储角色分离，不改变原生配置格式。

## 代价 / 风险

- 新增一个 PVC，卷角色必须进入全部保留/清理路径；不能只改 Deployment 模板。旧组合不因 CP 升级或 reconcile 隐式加卷或更新程序。
- 旧 rootfs 内容可能在显式更新时丢失，操作提示不得将“保留已有持久数据”扩大为保留全部手工安装内容。需要保留的 skill 应先导入平台再按已确认流程注入。
- 回退前需核对程序是否识别新角色和链接布局，保留原卷，不以清空内容或重建身份伪回退。持久卷不是灾备，不新增快照/恢复服务。
- 本决策不授权将插件依赖、CLI 登录状态或其他凭据加入该卷；相应功能须单独明确保存范围及凭据边界。

## 何时重新评估

出现必须隔离共享内容存储的真实需求，或原生不支持已选链接布局、有限额 SQLite 内容存储无法满足实际规模时，重新评估布局和交付方式。

## 证据与关联

- [#334](https://github.com/lorelum/agent-platform/issues/334)、[ADR 0032](./0032-skills-explicit-injection.md)
- [ADR 0025](./0025-resident-data-and-assets.md)、[ADR 0029](./0029-multi-agent-resident-environment.md)、[ADR 0031](./0031-omp-native-config-snapshots.md)
- [卷角色解释](../../internal/k8s/resident_facts.go)、[启动布局](../../workers/resident/resident-start)
