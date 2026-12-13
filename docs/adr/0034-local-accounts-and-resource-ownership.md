# ADR 0034: 平台本地账号、多用户资源归属与实例公共资源库

- **状态**：Accepted（承接 [#386](https://github.com/lorelum/agent-platform/issues/386)、[#388](https://github.com/lorelum/agent-platform/issues/388)、[#402](https://github.com/lorelum/agent-platform/issues/402)）
- **关联范围**：`internal/controlplane/accounts`、`internal/controlplane/usecase`、`internal/controlplane/adapters/{httpapi,sqlite}`、`web/`

## 决策摘要

平台采用内置本地账号（bcrypt 密码 + 进程内随机 opaque cookie 会话）替代共享管理 token 浏览器登录，管理 Bearer 独立绑定初始化管理员稳定 ID；全部常驻 Worker 与私人装配来源按稳定用户 ID 严格隔离；管理员可在实例内发布只读公共资源库供成员选用或复制，但已接受实例快照与私人凭据始终与公共库和发布者隔离。不引入外部统一身份框架，也不把独立 execution token 纳入平台账号。

## 背景与关键约束

早期共享管理 token 无法区分多人操作与资源归属，也不能在单副本 SQLite 架构下安全开放多用户访问。硬约束包括：禁止默认账号/默认密码与公开注册；未初始化前必须 fail-closed；不能为多用户引入外部会话存储或分布式鉴权服务；历史未映射资源不得被错误默认归管理员。

## 架构方案与职责边界

| 组件 / 所有者 | 负责（真源与规则） | 明确不负责（非目标） |
|---|---|---|
| `internal/controlplane/accounts` | 账号模型、bcrypt 校验、一次性临时密码与待改密标志、凭据撤销代次、唯一管理员绑定与离线初始化/恢复 | 外部 GitHub/Lark 身份、execution token、HTTP 会话存储 |
| `internal/controlplane/adapters/httpapi` | 进程内 opaque cookie 会话、Origin 校验、来源 IP 限速、待改密路由门禁与 `X-AP-Context: management` 上下文解析 | 持久跨重启会话、账号业务规则 |
| `internal/controlplane/adapters/sqlite` | 稳定账号与管理员绑定持久化、资源 `owner_id` 过滤与分页前授权、公共库发布与当前性事务校验 | 跨进程会话同步 |
| `internal/controlplane/usecase` | 账号禁用/重新启用与 Worker `release`/`wake` 的薄协调 | 批次队列、后台恢复循环或自动撤销第三方 OAuth |

## 关键设计选择与权衡

- **进程内随机 opaque cookie + 凭据代次撤销**：浏览器 Cookie 仅保存随机 opaque 会话令牌；CP 进程内存以令牌 SHA-256 摘要为索引，保存会话有效期与账号凭据代次。每次请求由 `accounts` 核对当前启用状态、角色与凭据代次；改密、重置、恢复与启停推进代次，阻止迟到登录建立会话；改名不改稳定 ID 也不撤销会话。代价是 CP 重启需重新登录，换取零外部会话存储复杂度。
- **一次性随机临时密码与强制改密**：创建普通账号（`POST /v1/users`）提交用户名；重置密码（`POST /v1/users/{userID}/password`）通过路径指定用户稳定 ID 并提交空 JSON 对象 `{}`（不允许额外字段）。两者均由服务端生成独立随机临时密码且仅在成功响应中一次性发放（`Cache-Control: no-store`），不存可读副本；登录后受待改密标志限制只能查会话、改密或注销，改密清除标志并推进代次。避免共享初始密码导致用户互推凭据。
- **管理 Bearer 与密码独立**：Bearer 绑定初始化管理员稳定 ID，逐请求检查状态与角色，不可兑换 cookie，密码变更不隐式轮换 Bearer；审计记录稳定操作者 ID，不记录密码/哈希，审计失败不回滚已完成的账号变更。
- **公共库与私人凭据隔离**：管理员发布/更新/下架公共 Skill、指令、MCP、Plugin，普通成员可浏览、直接选用或复制；下架或替换后拒绝新选用，但不破坏已有环境的已接受快照，也不暴露作者私人来源或凭据。

## 不变量、安全与恢复边界

- **多租户隔离**：查询必须先按 owner 过滤再分页；详情、日志、写入、原生操作及受理事务引用校验同 owner；来源名称在个人范围唯一，改名不迁移资源；未映射旧资源不推断归管理员。
- **管理上下文与个人上下文分离**：管理员个人上下文仅使用个人配置；显式 `X-AP-Context: management`（及管理 Bearer）维护全部 Worker，候选按目标 Worker owner 取值；网关管理、运行时供给写和执行环境准入仍管理员专属。
- **禁用与启用部分结果语义**：禁用先提交账号禁用与会话撤销，再逐 Worker 非阻塞尝试 `release`（持锁报 busy 不阻塞其他项），仅本次将 `running` 原子迁为 `released` 者标记 `disabled_release`。重新启用仅唤醒这些标记项，普通恢复后清标记；部分失败留给显式处置，不设后台重试队列。

## 代价、局限与重新评估条件

- **已接受代价**：CP 重启中断浏览器会话；禁用账号不自动撤销第三方 OAuth/Lark 凭据或已建立原生客户端的本地状态。
- **重新评估条件**：出现明确 SSO/OIDC 接入要求、多副本 CP 会话共享目标，或需要细粒度项目/团队 RBAC 时重新评估。

## 关联真源

- 契约：[control-plane.yaml](../../contracts/http/control-plane.yaml)
- 实现入口：`internal/controlplane/accounts/`、`cmd/control-plane/accounts.go`、`cmd/control-plane/ownership.go`
- 运维手册：[账号与资源归属运维](../operations/accounts-and-access.md)
