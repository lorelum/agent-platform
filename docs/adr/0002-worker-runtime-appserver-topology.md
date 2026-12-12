# ADR 0002 — Central Paseo 与 Worker 运维拓扑

- **状态**：Accepted

## 背景与约束

用户交互和平台运维必须作用于同一套原生程序与数据。另起一个平台专用 app-server，可能在独立路径上显示健康、目录可用，却不能证明用户经 Paseo 访问的实例正常；同时增加端口、进程所有者和退出清理责任。

共享 worker 是故障域，不是会话治理层。平台需要管理程序树、受限运维通道和资源生命周期，但不能复制 Paseo 的 agent/session 登记或以自身代理取代原生交互。

## 设计

Central Paseo 负责原版客户端协议、按 Worker 隔离的会话状态及原生 provider。常驻 Worker 在同一主容器运行 supervisord、受限进程桥和公共 TS 运维 runtime。Central 经当前 Pod UID 绑定的 mTLS 目标运行 Worker 内 Codex/OMP。

原生数据留在 worker 持久卷，平台不复制为 CP 会话数据。Paseo 稳定身份以独立 Secret 保存，见 [ADR 0026](./0026-paseo-identity-secret.md)。程序交付与固定组合见 [ADR 0029](./0029-multi-agent-resident-environment.md)。

## 替代方案与取舍

- **专用 app-server + 平台交互代理**：便于控制自有接口，但形成第二条交互链路和状态解释，故不采用。
- **每容器运行独立 Paseo daemon**：原生进程与交互服务同容器，但副本间状态分散、证书/端口治理复杂且增加每容器常驻开销。
- **Central Paseo 管交互 + Worker Bridge 管受限原生进程 + TS runtime 管受限运维**：采用。保留同一原生路径和明确进程所有者；接受 Central 为共享交互入口、桥接与运维通道须分别观察的代价。

## 理由与故障边界

交互与运维共用同一套原生程序和工作区。运维 runtime 通过该 Worker 的原 Paseo Host 进行定向会话操作。Worker 进程桥负责回收失联的原生进程。会话恢复依据原生历史和已确认回执。

配置应用失败或未知保留 Pod；不得因 IPC 失败自动重建。模型目录刷新与定向 reload 见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)，OMP 快照见 [ADR 0031](./0031-omp-native-config-snapshots.md)。实际启动与停止参数以 `workers/resident/` 的脚本、supervisor 配置为准。

## 运行后果

`supervisord` 托管 `worker-bridge` 与 `agent-runtime`，bridge 退出直接触发容器退出而不原地隐式重启；原生子进程由 bridge 在独立 PID namespace 内回收，不能靠按名称杀进程修复。Central 重启会影响所有 Worker 的客户端连接，配置应用失败绝不通过重启 Pod 或 Central 兜底。变更进程树或交互入口时须验证实际用户路径，而非只检查旁路端口。详见 [ADR 0036](./0036-worker-bridge-mtls-and-terminal.md)。
