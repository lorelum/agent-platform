# ADR 0036: Paseo Central、Worker Bridge mTLS 与工作区/终端边界

- **状态**：Accepted（承接 [#445](https://github.com/lorelum/agent-platform/issues/445)–[#474](https://github.com/lorelum/agent-platform/issues/474)）
- **关联范围**：`cmd/worker-bridge`、`internal/workerbridge`、`internal/workercontract`、`internal/controlplane/adapters/kubernetes/worker_bridge_*.go`、`workers/resident/`

## 决策摘要

常驻 Worker 容器不再运行独立 Paseo daemon，改为由集群内共享的 `paseo-central` 承接原版客户端协议与 Host/会话状态，经 CP 私有 mTLS 准入（`:8091`）获取经核验的目标 Pod 后，通过 Pod UID 绑定的 mTLS 通道直连 Worker 容器内的 `worker-bridge`（`:4601` 执行与工作区、`:4602` 终端）。原生 Agent 进程由 bridge 在 bubblewrap user/PID namespace 内受限拉起并严格回收，CP 独立 Run 复用 `:4601` 但使用独立客户端角色隔离授权。

## 背景与关键约束

每 Worker 运行独立 Paseo daemon 带来高内存开销、分散的客户端状态与复杂的容器内 supervisor 治理。将交互面集中到 Central 后，必须守住四条硬约束：跨 Worker 与跨用户严格隔离；防止过期或被替换 Pod 接收新任务；不把 bridge 或运维凭据泄露给原生子进程；子进程（含脱离会话组进程）在取消或断连时必须可靠回收。

## 架构方案与职责边界

```text
Paseo 客户端 → Traefik 通配入口 → paseo-central (:6767)
                                     ├─ mTLS :8091 → CP 准入与状态流（paseo-admission.yaml）
                                     └─ mTLS :4601 / :4602 → Worker Bridge（Pod UID 绑定）
CP runworker ─────────────────────────→ mTLS :4601 → Worker Run Host（独立 clientAuth 角色）
```

| 组件 / 所有者 | 负责（真源与规则） | 明确不负责（非目标） |
|---|---|---|
| `paseo-central`（外部配套服务） | 原版客户端握手、按 Worker 隔离的 Host/原生会话展示与重连 | CP 资源生命周期、多用户账号真源 |
| CP 准入与证书签发（`cmd/control-plane`、`controlplane/adapters/kubernetes`） | `:8091` 准入核验（密码、owner、目标 Pod UID）、签发 90 天 Pod 绑定叶证书与 1 小时 Run 短期叶证书 | 代理原生客户端流量、直接执行原生子进程 |
| `cmd/worker-bridge` / `internal/workerbridge` | 校验 mTLS 客户端角色与 Pod UID、`ap-worker-bridge.v2` 进程桥、`/v1/workspace/*`、`/v1/skills`、`:4602` 终端与 `runhost` | 绕过 CP 决定跨实例权限、本地持久化账号授权 |

## 关键设计选择与权衡

- **SPIFFE URI + Pod UID 强绑定 mTLS**：Worker 服务端叶证书带唯一 URI `spiffe://agent-platform/worker-bridge/worker/<podUid>` 与 `serverAuth`，Central 与 CP 探测叶带 `spiffe://agent-platform/worker-bridge/central` 与 `clientAuth`，CP Run 客户端叶使用独立 `run-control-plane` 角色且只允许进入 Run 路由。双端强制校验证书链、hostname、用途与精确 Pod UID，杜绝错连旧 Pod。
- **90 天叶证书与 Recreate 轮换**：Worker 叶子最长 90 天（不超过签发根有效期，与同集群 mTLS 客户端叶周期对齐）、剩余不足 1 天由 reconciler 撤下准入目标并 Recreate Pod 更换私钥；依托私网隔离、Pod UID 强绑定与 CP 准入撤回守住边界，以有限周期加重建换取零动态证书热载复杂度，代价是到期轮换时在途执行可能中断并由 Central 标记 `unknown`。
- **bubblewrap namespace + tmpfs 遮蔽与严格回收**：每次原生进程启动进入独立 user/PID namespace 与新 `/proc`，对 `/etc/worker-bridge`、`/etc/ipc`、`/root/.paseo`、`/run/ap-worker-terminal` 叠加 `--tmpfs` 遮蔽，按白名单过滤环境变量。连接断开或 `TERMINATE` 时向 monitor 进程组发送 SIGKILL 触发 namespace PID 1 回收全部后代进程；回收失败时 bridge 主动退出，由容器运行时收尾。
- **有界工作区与受限 Git 接口**：`/v1/workspace/*` 使用 `openat2` + 拒绝符号链接防逃逸，单 Worker 限 2 并发与 5 秒预算，单文件/Git stdout 上限 1 MiB；终端 `:4602` 以 Worker 原生用户运行，权限边界等同允许该用户执行命令。

## 不变量、安全与恢复边界

- **连接与写入权预约**：`/v1/process` 强制子协议 `ap-worker-bridge.v2`，通过 `PREPARE_START` / `writerKey` 防止同 Agent 并发双写；单 Worker 最多 8 条升级连接，满载返回 `503`。
- **凭据角色隔离**：bridge 凭据与公开 Host 密码、WorkerOps IPC token 严格分离，绝不传入原生子进程 env。
- **桥接与容器同生共死**：`supervisord` 托管 `worker-bridge` 与 `agent-runtime`，bridge 退出直接终止 PID 1 交由 Kubernetes 重建，不在同 Pod 内掩盖未回收僵尸进程。

## 代价、局限与重新评估条件

- **已接受代价**：Central 成为客户端共享入口，Central 重启会中断全部 Worker 的活跃连接；bridge 强依赖 Linux user/PID namespace 与当前 seccomp/AppArmor/`procMount` 模板；CP 与 Central 协议升级需配对执行。
- **重新评估条件**：需要非 Linux Worker、强多租户容器内隔离或 Central 高可用多活时重新评估。

## 关联真源

- 契约：[paseo-admission.yaml](../../contracts/http/paseo-admission.yaml)、[worker-bridge v2](../../contracts/worker-bridge/v2/protocol.md)、[workspace-read v1](../../contracts/worker-bridge/workspace-read/v1/protocol.md)、[worker-codex-terminal-activity.yaml](../../contracts/http/worker-codex-terminal-activity.yaml)、[Agent Run v1](../../contracts/agent-run/v1/protocol.md)
- 实现入口：`cmd/worker-bridge/`、`internal/workerbridge/`、`internal/workercontract/`、`internal/controlplane/adapters/kubernetes/worker_bridge_*.go`
- 运维手册：[常驻环境与 Paseo 运维](../operations/resident-and-paseo.md#central-paseo-准入和-worker-证书)
