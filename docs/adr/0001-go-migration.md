# ADR 0001: Go 编排面与 TS 运维执行端

- **状态**：Accepted

## 设计

Go control-plane 负责资源编排、SQLite 持久化和 HTTP API；`workers/ops-runtime` 是 worker 内受限 TS 运维执行端，React 控制台只访问 Go API。Paseo/原生客户端拥有交互与历史，CP 不登记或转发 thread/turn/session。

保留一个 Go module、一个 CP SQLite 和真实 npm/镜像边界。Go 使用 client-go 管理 Kubernetes；原生格式和装配所有权见 [ADR 0033](./0033-domain-ownership-and-controlplane.md)。独立网关的依赖与代理边界见 [ADR 0003](./0003-llm-gateway-v2.md)。

## 理由与边界

Go 适合资源编排与静态二进制交付，TS 复用原生客户端生态；两栈通过明确运维契约协作，不因此建立平台会话服务。HTTP 唯一源为 `contracts/http/`，运维 IPC 唯一源为 `contracts/ipc/worker-ops.schema.json`。

常驻和临时执行使用不同生命周期，分别见 [ADR 0029](./0029-multi-agent-resident-environment.md)、[ADR 0020](./0020-pi-ephemeral-execution.md)。模型密钥仅以集群 Secret 持久化，不入普通 DB、镜像或日志。
