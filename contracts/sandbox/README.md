# AP Sandbox 契约导航

外部程序使用控制面 HTTP API；控制面通过独立的 mTLS 协议访问工作区内的 daemon。部署要求、Caller 凭据和首次调用见[接入指南](../../docs/operations/sandbox.md)。

## 外部调用

- [Control Plane OpenAPI](../http/control-plane.yaml) 定义请求、响应、状态码和错误码。`GET /v1/sandbox/capabilities` 查询权限与限额，`GET /v1/sandbox/templates` 查询模板，`GET /v1/sandboxes` 按 Caller 列出现场。
- [HTTP 语义与限额](http/slice-a-staging.md) 说明创建、上传和执行的幂等键、指纹、超时与恢复边界。响应丢失时先按原键查询，不盲目创建新任务。
- [请求示例与故障恢复](http/slice-a-examples.md) 展示文件校验、命令执行和日志读取。文件与日志只在现场可用期间提供；释放前应下载并校验所需结果。

## 控制面与 daemon

- [内部协议 v1](daemon/v1/protocol.md) 定义实例身份、活动互斥、空闲回收、上传、导出、命令和日志。
- [共享协议类型](daemon/v1/wire.go) 只依赖 Go 标准库。镜像构建只引入 `contracts/sandbox/daemon/v1/`，不依赖控制面或 Kubernetes 客户端。
- [ADR 0038](../../docs/adr/0038-ephemeral-sandbox-domain.md) 说明信任边界与交付约束。

公开 HTTP 变更须同步 OpenAPI 和 `web/src/api/types.ts`。内部协议变更须同步两端实现和样例；不兼容升级须支持在途实例，或先停止受理并排空。
