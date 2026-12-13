# ADR 0035: 外部连接授权与交付（GitHub OAuth 与 Lark 应用/用户授权）

- **状态**：Accepted（承接 [#343](https://github.com/lorelum/agent-platform/issues/343)、[#377](https://github.com/lorelum/agent-platform/issues/377)）
- **关联范围**：`internal/controlplane/assembly/connections`、`internal/controlplane/adapters/{github,kubernetes}`、`workers/resident/`、`workers/ops-runtime/src/lark`

## 决策摘要

GitHub 与 Lark 两类外部集成均由平台集中管理命名共享配置与集群 Secret，按受控边界投影给 Worker 消费，避免把登录流程或长期应用密钥散落进普通 PVC：GitHub 在 CP 侧以独立 tmpfs 隔离目录运行固定 `gh` 完成原生 OAuth device flow，每用户一份配置、创建 Worker 必选且固定关联；Lark 应用 `appSecret` 走共享 Secret 派生每 Worker 固定 Secret 并以 FD 注入受管 CLI，可选用户级授权由 Worker 内受限原生 CLI 自行维护并落专属加密保护目录。

## 背景与关键约束

手填 PAT 维护成本高且无法统一轮换；放任每个 Worker 自行登录又会把账号状态与交互进程分散到各实例。硬约束包括：浏览器与普通日志/DB/PVC 不得接触 `device_code`、OAuth token 或 `appSecret`；Secret 与 SQLite 非分布式事务，取消与超时不能导致凭据串写或未知提交被静默覆盖。

## 架构方案与职责边界

| 组件 / 所有者 | 负责（真源与规则） | 明确不负责（非目标） |
|---|---|---|
| `internal/controlplane/assembly/connections` | GitHub 稳定数字账号/OAuth 尝试状态机、Lark 稳定 `appId`/平台命名配置、共享引用与删除守卫、显式注入政策 | 通用 OAuth 框架、持有 Lark 用户 token 刷新真源 |
| `internal/controlplane/adapters/github` | CP 内受控 `gh` device flow 进程与独立私有 tmpfs 隔离、`/user` 数字 ID 与 scopes 核验 | 在 Worker 执行 GitHub 登录、管理仓库级细粒度权限 |
| `internal/controlplane/adapters/kubernetes` | `<config-id>-oauth`、`<config-id>-app` 共享 Secret 与 `<worker-id>-lark` 派生 Secret 投影 | 跨实例复制用户原生授权 |
| `workers/resident/` & `workers/ops-runtime/src/lark` | 固定 `gh`/Git helper 与 `lark-cli`（FD `/proc/self/fd/3` 读密钥）、Lark 受限用户状态/显式 scopes 授权/本地退出 | 任意 shell/路径透传、业务 API 探测或后台 token 刷新器 |

## 关键设计选择与权衡

### 1. GitHub 网页 OAuth（Device Flow）
- 复用 CP 内固定 `gh` 的原生 GitHub CLI OAuth App（基础 scopes：`repo, read:org, gist`），不自建 OAuth App 或手工 PAT 兼容回退；代价是接受广泛 `repo` scopes 与组织/SSO 限制，换取零自建刷新器复杂度。
- 每次授权尝试独占私有可写 tmpfs 目录（`HOME`/`GH`/`XDG`/`TMP` 全指向该目录，启动校验非磁盘降级），结束等待子进程退出并删除目录后才进入保存；进程内存维护 15 分钟等待与同配置互斥，不扩展为持久工作流。
- 每平台用户仅有一份 GitHub 配置，创建 Worker 必选且创建后固定关联，不提供切换/断开；同账号重新授权只更新共享 `<config-id>-oauth` Secret，不重建 Pod，拒绝跨数字账号替换。

### 2. Lark 应用注入与可选用户授权
- 创建 Worker 时 Lark 可选；运行中可在生命周期锁内显式注入、更换或移除，CP 按最后接受选择派生固定 `<worker-id>-lark` Secret 整目录只读挂载 `/etc/platform-lark`（`0400`），不修改 Pod 模板或重建 Pod。
- `workers/resident/lark-cli` 每次调用固定同一投影代际并以 `/proc/self/fd/3` 注入密钥 FD，默认 `defaultAs: bot`，用户操作显式 `--as user`。
- 用户级 OAuth token、刷新与 DPoP 完全由原生 CLI 拥有，隔离存放在 `/var/lib/worker-content/lark/<config-id>/{config,data}`，CP/HTTP/IPC 不传 token 或 `device_code`。该目录及备份的窄凭据例外见 [ADR 0025](./0025-resident-data-and-assets.md#lark-原生认证的窄凭据例外377)。

## 不变量、安全与恢复边界

- **防串写与未知提交保护**：GitHub 保存携带 `resourceVersion` 且禁止隐式 Retry-After 重放；取消/到期在保存前复查，写结果不明保留 `unconfirmed` 并阻止本进程同配置再次授权/删除，由维护者核对后显式处置。Lark 登录等待不长期占用公共 native writer，取消先等子进程退出再回读，未确认记为 `interrupted-write-unconfirmed`。
- **共享引用与恢复**：DB 外键拒绝删除仍有 Worker 引用的配置；单 Worker `purge` 只清派生副本，不删共享 Secret；重启、Pod 替换与 `release/wake` 复用 GitHub 当前共享 OAuth Secret 与 Lark 最后接受应用选择，不回退旧选择、不跨 Worker 搬运授权。
- **状态分层**：Secret 写入成功不等于 kubelet 投影完成，投影与 `auth status` 不等于目标仓库/业务权限可用；平台移除或本地退出不等于撤销上游服务端全部授权。

## 代价、局限与重新评估条件

- **已接受代价**：GitHub 授权依赖广泛 `repo` scopes 且单用户单配置；含 Lark 专用目录的 `worker-content` 卷备份须按敏感数据管控。
- **重新评估条件**：出现必须细粒度限定仓库（GitHub App）或同一用户多 GitHub 账号需求，或 Lark CLI 改变凭据存储/刷新契约时重新评估。

## 关联真源

- 实现入口：`internal/controlplane/assembly/connections/`、`internal/controlplane/adapters/github/`、`internal/controlplane/adapters/kubernetes/{github,lark}_secrets.go`、`workers/ops-runtime/src/lark/`
- 运维手册：[装配与外部集成运维](../operations/assembly-and-integrations.md)
