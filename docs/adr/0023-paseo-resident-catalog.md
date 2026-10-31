# ADR 0023: 常驻交互经 Paseo，配置失败保留 Pod

- **状态**：Proposed

## 设计

常驻 Codex/OMP 的交互统一经 Paseo，平台不部署专用 Codex WebSocket 进程或观察器。supervisord 直接托管官方 Paseo server supervisor owner，不通过同步 CLI 包装层间接托管；正常停止交由 owner 清理子树，不按名称杀原生进程或删除 PID lock。

资源探针与配置采用证据分开：readiness 观察 Paseo 健康，liveness 观察运维 IPC，正常原生配置操作不应导致容器重启。实际程序、停止预算与探针定义以 `workers/resident/` 和 `internal/adapters/kubernetes/` 为准。

配置应用只更新 owned 投影，经 IPC 做文件确认、目标目录刷新及原生 reload，见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)。文件、目录、逐会话回执是不同证据，不证明推理或活动任务续跑；不补造历史成功。

## 理由与恢复边界

独立原生实例的健康不能证明用户实际 Paseo 路径，自动重建还会丢失可写层。配置失败、缺证据、超时或断线均保留 Pod，明确 failed/unknown；旧 worker 不支持时拒绝，不自动重试破坏性效果。

程序升级/用户显式重建与配置应用分离。开放应用前需配套 CP/UI/worker；回退先暂停应用，不能与含自动重建兜底的 CP 混用。数据、配对和身份分别保留，不能由局部镜像测试推断真实集群已验收。
