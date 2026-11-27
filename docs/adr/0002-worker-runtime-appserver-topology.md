# ADR 0002: worker 内 Paseo 与运维 runtime 拓扑

- **状态**：Accepted

## 背景与约束

用户交互和平台运维必须作用于同一套原生程序与数据。另起一个平台专用 app-server，可能在独立路径上显示健康、目录可用，却不能证明用户经 Paseo 访问的实例正常；同时增加端口、进程所有者和退出清理责任。

共享 worker 是故障域，不是会话治理层。平台需要管理程序树、受限运维通道和资源生命周期，但不能复制 Paseo 的 agent/session 登记或以自身代理取代原生交互。

## 设计

常驻环境在同一主容器运行 supervisord、Paseo 原生 PID-lock supervisor 和公共 TS 运维 runtime。Codex/OMP 由 Paseo 原生 provider 管理，不另设平台专用 Codex WebSocket 实例、4500 端口或 WS observer。

原生数据留在 worker 持久卷，平台不复制为 CP 会话数据。Paseo 稳定身份以独立 Secret 保存，见 [ADR 0026](./0026-paseo-identity-secret.md)。程序交付与固定组合见 [ADR 0029](./0029-multi-agent-resident-environment.md)。

接受 `central-v1` 的实例将原生会话入口绑定到 Pod 内 loopback，独立中央入口只负责认证与转发。真实 Session、agent 程序、插件、终端和回执均在 worker 内；中央故障中断观察连接，不直接停止其他 Pod 的任务。中央需经过 CP 授权才可触发当前 Pod 的原生 restart；共享中央不响应用户 daemon shutdown 或更新。原生本地入口不变。

## 替代方案与取舍

- **专用 app-server + 平台交互代理**：便于控制自有接口，但形成第二条交互链路和状态解释，故不采用。
- **Paseo 同时承接交互与全部平台运维**：减少一个执行进程，但把平台文件效果、确认和版本契约混入第三方交互面。
- **Paseo 管交互，TS runtime 管受限运维**：保留同一原生路径和明确进程所有者；接受两个服务的健康与故障必须分别观察。

## 理由与故障边界

交互与运维共用实际原生路径，避免另一个 app-server 的状态和健康误作用户路径证据。supervisord 管进程，Paseo 管原生子树；CP 不以进程重启承诺活动 turn 或终端续接。

配置应用失败或未知保留 Pod；不得因 IPC 失败自动重建。模型目录刷新与定向 reload 见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)，OMP 快照见 [ADR 0031](./0031-omp-native-config-snapshots.md)。实际启动与停止参数以 `workers/resident/` 的脚本、supervisor 配置为准。

## 运行后果

公共 supervisor、Paseo owner 和原生子进程必须有明确停止顺序，不能靠按名称杀进程或删除 PID lock 修复。共享 Paseo 的重启会影响所有 agent，不能用作某项配置应用的隐式兜底。变更进程树或交互入口时须验证实际用户路径，而非只检查旁路端口。
