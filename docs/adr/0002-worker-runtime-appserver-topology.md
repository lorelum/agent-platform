# ADR 0002: worker 内 Paseo 与运维 runtime 拓扑

- **状态**：Accepted

## 设计

常驻环境在同一主容器运行 supervisord、Paseo 官方 server supervisor 和公共 TS 运维 runtime。Codex/OMP 由 Paseo 原生 provider 管理，不另设平台专用 Codex WebSocket 实例、4500 端口或 WS observer。

原生数据留在 worker 持久卷，平台不复制为 CP 会话数据。Paseo 稳定身份以独立 Secret 保存，见 [ADR 0026](./0026-paseo-identity-secret.md)。程序交付与固定组合见 [ADR 0029](./0029-multi-agent-resident-environment.md)。

## 理由与故障边界

交互与运维共用实际原生路径，避免另一个 app-server 的状态和健康误作用户路径证据。supervisord 管进程，Paseo 管原生子树；CP 不以进程重启承诺活动 turn 或终端续接。

配置应用失败或未知保留 Pod；不得因 IPC 失败自动重建。模型目录刷新与定向 reload 见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)，OMP 快照见 [ADR 0031](./0031-omp-native-config-snapshots.md)。实际启动与停止参数以 `workers/resident/` 的脚本、supervisor 配置为准。
