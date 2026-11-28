# ADR 0002: worker 内 Paseo 与运维 runtime 拓扑

- **状态**：Accepted

## 背景与约束

用户交互和平台运维必须作用于同一套原生程序与数据。另起一个平台专用 app-server，可能在独立路径上显示健康、目录可用，却不能证明用户经 Paseo 访问的实例正常；同时增加端口、进程所有者和退出清理责任。

共享 worker 是故障域，不是会话治理层。平台需要管理程序树、受限运维通道和资源生命周期，但不能复制 Paseo 的 agent/session 登记或以自身代理取代原生交互。

## 设计

常驻环境在同一主容器运行 supervisord 和公共 TS 运维 runtime。standalone 由官方 Paseo supervisor 运行本地 daemon。`remote-v1` 由常驻执行端管理原生 provider、插件和 PTY，一个共享 Central 维护按 worker 隔离的客户端连接、会话管理和订阅。Central 经私有绑定连接读写原卷上的状态。CP 管理实例、授权和生命周期，路由与写者交接见 [ADR 0007](./0007-worker-exposure-paseo-vhost.md)。

原生数据留在 worker 持久卷，平台不复制为 CP 会话数据。Paseo 稳定身份以独立 Secret 保存，见 [ADR 0026](./0026-paseo-identity-secret.md)。程序交付与固定组合见 [ADR 0029](./0029-multi-agent-resident-environment.md)。

## 替代方案与取舍

- **专用 app-server + 平台交互代理**：便于控制自有接口，但形成第二条交互链路和状态解释，故不采用。
- **Paseo 同时承接交互与全部平台运维**：减少一个执行进程，但把平台文件效果、确认和版本契约混入第三方交互面。
- **Paseo 管交互，TS runtime 管受限运维**：保留同一原生路径和明确进程所有者；接受两个服务的健康与故障必须分别观察。

## 理由与故障边界

交互与运维共用实际原生路径。standalone 的定向 reload 通过 Pod 内 Paseo SDK。`remote-v1` 的定向 reload 使用 CP 随运维 IPC 交付的同 Pod UID 短期维护授权。Central 通过对应 resident 执行原生操作，公共客户端登录与维护授权各自独立。

配置应用失败或未知保留 Pod；不得因 IPC 失败自动重建。模型目录刷新与定向 reload 见 [ADR 0030](./0030-targeted-codex-catalog-reload.md)，OMP 快照见 [ADR 0031](./0031-omp-native-config-snapshots.md)。实际启动与停止参数以 `workers/resident/` 的脚本、supervisor 配置为准。

## 运行后果

supervisord 和原生子进程须按明确的所有权和顺序停止。Central 断线会断开客户端，仍存活的 resident 可继续已接收的原生操作与 PTY。Paseo 客户端的重启作用于目标 worker 的 provider 和插件，默认保留其 PTY。CP 的实例重启会替换 Pod，重建后的运行结果须分别核对计划镜像、Pod UID、就绪和 IPC。
