# ADR 0023: 常驻交互经 Paseo，配置失败保留 Pod

- **状态**：Accepted

## 背景与约束

资源探针必须观察实际用户路径。独立 Codex WebSocket 实例即使正常，也不能证明 Paseo 管理的原生实例健康；通过共享重启“修复”配置，还会影响其他 agent 和用户可写层。

平台需要明确进程 owner、停止责任及配置失败时的保留行为，不需要另一套会话登记、终端或后台任务管理。

## 替代方案与取舍

- **Paseo 外再运行平台专用交互实例**：便于复用专属适配，但引入旁路健康证据和重复进程。
- **任意配置错误触发 supervisor/Pod 重启**：可重新读取启动配置，却扩大故障和数据影响，且丢失原始现场。
- **官方 owner 管原生子树，配置经受限 IPC 定向应用**：采用。探针和应用结果分开，失败保留 Pod，接受局部失败与 unknown 的人工处理成本。

## 设计

常驻 Codex/OMP 的交互统一经 Central Paseo 与 Worker Bridge，平台不部署专用 Codex WebSocket 进程或观察器。容器内 `supervisord` 托管 `worker-bridge` 与 `agent-runtime`，bridge 退出时直接终止容器进程以交由 Kubernetes 恢复；原生子进程由 bridge 在独立 PID namespace 内清理，不按名称杀原生进程。

资源探针与配置采用证据分开：readiness 探测 Worker Bridge TCP `:4601`，liveness 观察运维 IPC，正常原生配置操作不应导致容器重启。实际程序、停止预算与探针定义以 `workers/resident/` 和 `internal/controlplane/adapters/kubernetes/` 为准。

配置应用只更新 owned 投影，经 IPC 做文件确认、经 Central 做目标目录刷新及原生 reload，见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)。文件、目录、逐会话回执是不同证据，不证明推理或活动任务续跑；不补造历史成功。

## 理由与恢复边界

独立原生实例的健康不能证明用户实际 Paseo 路径，自动重建还会丢失可写层。配置失败、缺证据、超时或断线均保留 Pod，明确 failed/unknown；旧 worker 不支持时拒绝，不自动重试破坏性效果。

程序升级/用户显式重建与配置应用分离，不以自动重建兜底配置应用失败。数据、配对和身份分别保留，不能由局部镜像测试推断真实集群已验收。
