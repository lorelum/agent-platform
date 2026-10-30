# execution-smoke

一次命令提交一个 execution，轮询至终止，取回产物并校验 SHA-256，输出 Pi 最后一条 assistant 文本。

- 只调用公开契约 `/v1/executions*`（`contracts/http/control-plane.yaml`），标准库实现，不引用平台内部包（`go test` 含依赖检查）。
- 只使用执行凭据 `AP_EXECUTION_TOKEN`（仅环境变量）；不读取管理 token，不接触上游 key。
- 不重试、不持久化、无批量；幂等键每次运行随机生成。

## 运行

```bash
export AP_EXECUTION_TOKEN=<执行凭据>
go run ./cmd/execution-smoke \
  -base-url https://<cp-host> \
  -environment <已准入环境名> \
  -protocol responses \
  -model <模型ID> \
  -prompt 'Use the bash tool to run: echo tool-ok . Then reply with the single word done.' \
  -timeout 300
```

- `-timeout`：执行期限秒数，1–3600，默认 300。
- `-cancel-after 20s`：到点发送一次取消，默认关闭。

示例：

- 定时取消：加 `-cancel-after 20s`，预期 `termination` 为 `reason=cancelled`，退出 1。
- 短期限：`-timeout 5`，预期 `reason=deadline_exceeded`，退出 1。
- 三协议工具轮：分别传 `-protocol responses`、`-protocol chat`、`-protocol messages`，`-model` 用该环境可用的模型 ID；提示词同上。

## 输出与退出码

输出逐行：`execution`、`idempotency-key`、`termination`（原始终止事实）、`delivery`（产物状态；通过时含 sha256 与字节数，拒读时给原因）、`assistant`（最后一条 assistant 文本）、`result`。

- 退出 0：`reason=exited` 且 `exitCode=0`，摘要校验通过，日志中有 assistant 文本。
- 退出 1：其余全部情况（取消、超时、产物不可用或过期、摘要不符、不安全归档、无文本、HTTP/网络错误）。
- 退出 2：缺少参数或 `AP_EXECUTION_TOKEN`。

退出 0 只表示上述三项检查通过，不等于模型任务已正确完成。

## 产物读取边界

产物只在内存中处理，不解包到磁盘。先比对 `X-Artifact-SHA256` 与记录中的 `sha256`，匹配后才读取。拒绝链接、硬链接、特殊文件、绝对路径与 `..`。上限：下载 64 MiB、单成员 8 MiB、累计声明大小 33 MiB、条目 2001（为 collector 追加的 manifest 留余量）。这些是工具侧上限，不属于公开契约。

## 测试

```bash
go test ./cmd/execution-smoke
```

本地 httptest 与 tar/gzip，无需集群或真实模型。真实三协议工具轮、取消与超时的 live 验收待 infra-gitops #34 部署后进行。
