# ADR 0001: Go 编排面与 TS 运维执行端

- **状态**：Accepted

## 背景与约束

平台同时承担 Kubernetes 资源治理和原生 agent 运维，两者依赖的生态不同。资源供给、并发受理、持久化与 HTTP API 需要稳定的基础设施实现；原生客户端、目录发现与加载操作则需要跟随 Node/TS 生态。强制单语言会把其中一侧变成自行维护的适配层。

语言边界不能变成两套业务真源：环境状态、引用和受理事务由 Go 拥有，TS 只执行受限运维效果；交互和历史仍归 Paseo/原生客户端。前端只访问 Go，不直接操作 Kubernetes、worker IPC 或模型密钥。

## 设计

Go control-plane 负责资源编排、SQLite 持久化和 HTTP API；`workers/ops-runtime` 是 worker 内受限 TS 运维执行端，React 控制台只访问 Go API。Paseo/原生客户端拥有交互与历史，CP 不登记或转发 thread/turn/session。

保留一个 Go module、一个 CP SQLite 和真实 npm/镜像边界。Go 使用 client-go 管理 Kubernetes；原生格式和装配所有权见 [ADR 0033](./0033-domain-ownership-and-controlplane.md)。独立网关的依赖与代理边界见 [ADR 0003](./0003-llm-gateway-v2.md)。

## 替代方案与取舍

| 方案 | 收益 | 不采用的原因 |
|---|---|---|
| 全 Go | 单一语言与静态交付，编排依赖一致 | 需要额外维护原生客户端生态的适配；不能仅为单二进制目标重写已有运维能力 |
| 全 TS | 原生生态与前端同栈 | 编排侧失去 Go/client-go 的既有实现与并发模型，不能消除进程和契约边界 |
| Go 编排 + TS 受限执行 | 各侧使用实际适合的依赖，业务所有权明确 | 接受两栈及 IPC 维护成本，禁止把领域规则复制到两端 |

## 理由与边界

Go 适合资源编排与静态二进制交付，TS 复用原生客户端生态；两栈通过明确运维契约协作，不因此建立平台会话服务。HTTP 唯一源为 `contracts/http/`，运维 IPC 唯一源为 `contracts/ipc/worker-ops.schema.json`。

常驻和 Sandbox 使用不同生命周期，分别见 [ADR 0029](./0029-multi-agent-resident-environment.md)、[ADR 0038](./0038-ephemeral-sandbox-domain.md)。模型密钥仅以集群 Secret 持久化，不入普通 DB、镜像或日志。

## 代价与重新评估条件

需要同时维护 Go、TS 和跨语言错误/版本语义；TS 故障不等于环境已停止，IPC 返回也不等于原生实际采用。CP 保持 Go 与静态控制台，Node 留在真实 worker 执行边界；CP 不启动或监督本地 TS 子进程，TS 运维调用只经实际 worker 的 TCP 通道执行。

只有实际运维依赖或独立运行需求发生变化时重新评估语言/进程分工；新增一个 agent 不构成拆服务、拆库或重建会话平台的理由。
