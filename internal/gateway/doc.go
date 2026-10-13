// Package gateway 实现 llm-gateway v2（ADR 0003 / Issue #66）。
//
// 职责边界：
//   - 数据面 :8080：白名单代理（POST /v1/responses、/v1/chat/completions、/v1/messages；GET /v1/models），
//     丢弃入站凭据并按协议注入上游凭据（messages 用 x-api-key）；SSE 透传；POST 零重放；
//   - 管理面 :8081：Bearer admin-token 保护的管理 API 与进程级 /healthz；
//   - 配置：不可变 ConfigSnapshot 经原子指针替换，在途请求持旧快照完成；
//   - Secret：SecretStore 抽象（FakeSecretStore 用于单元测试，k8srest.go 为标准库实现）。
//
// 纪律：本包只依赖标准库（二进制依赖闭包由 deps_test 校验，ADR 0003 stdlib-only）；
// 错误 typed（fmt.Errorf + %w）；密钥值不进日志与错误文本。
package gateway
