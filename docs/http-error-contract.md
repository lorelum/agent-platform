# control-plane HTTP 错误契约

## 信封与处理链路

CP 的结构化错误响应为 `{error: {code, message, status, traceId}}`：

- `code` 属于 [OpenAPI Error.code](../contracts/http/control-plane.yaml) 的封闭枚举。
- `status` 与 HTTP 状态码一致，`message`、`traceId` 非空。
- `Content-Type` 为 `application/json`，`X-Trace-ID` 与 `error.traceId` 相同。

[HTTP 层](../internal/controlplane/adapters/httpapi/errors.go) 有两条输出路径：handler 直接调用 `writeAPIError`；领域或依赖错误经 `writeMappedAPIError -> classifyAPIError -> writeAPIError`。分类使用 `errors.Is` / `errors.As`，支持包装后的错误。

Catalog 名称重复、镜像映射仍被引用、附加配置版本过期沿用 `409 CONFLICT`，由拥有事实的存储分支标记，再映射为安全的中文原因与纠正操作；不从通用冲突或原始数据库文本猜原因。生命周期 handler 只将明确的 `ErrInvalidState` 状态守卫映射为操作相关提示，其他冲突不冒充状态拒绝。未知异常与跨 owner 访问保留安全兜底和存在性隐藏。

生命周期服务不可用时返回 `503 INTERNAL`，不凭数据库中的 `released` 状态宣称释放成功；正常幂等释放由生命周期服务处理。

控制台直接展示主要原因；折叠的“技术信息”仅提供 code/traceId。附加配置失败保留草稿及其原版本，刷新不会重置草稿版本；显式放弃草稿并成功读取最新配置后才能开始新的编辑基线。未知写入结果仍要求刷新核验，不自动重试。

## 当前错误分类

| code | HTTP status | 场景 |
| --- | --- | --- |
| `INVALID_ARGUMENT` | 400 / 405 | 请求参数或格式错误、方法拒绝、gateway 请求无效 |
| `UNAUTHORIZED` | 401 | token 未配置或认证失败 |
| `NOT_FOUND` | 404 | 路由或资源不存在 |
| `CONFLICT` | 409 | 资源冲突、容器数量限制、上游组冲突 |
| `INVALID_STATE` | 409 | release/purge/restart 被容器状态拒绝 |
| `MODEL_UNAVAILABLE` | 422 | 容器创建使用不支持的 framework |
| `CONFIG_INVALID` | 422 | 配置或模型目录无效 |
| `INTERNAL` | 500 / 502 / 503 / 504 | 未知错误、依赖不可用或通用代理失败 |
| `CONFIRM_REQUIRED` | 400 | purge 缺少 `confirm` 参数 |
| `UPSTREAM_ALIAS_NOT_FOUND` | 404 | 指定的预置上游 alias 不存在 |
| `UPSTREAM_NOT_CONFIGURED` | 503 | 模型上游凭据未配置 |
| `UPSTREAM_AUTH_FAILED` | 502 | 模型上游拒绝凭据 |
| `UPSTREAM_ENDPOINT_UNSUPPORTED` | 502 | 模型上游不支持 `/v1/models` |
| `UPSTREAM_TIMEOUT` | 504 | 上游模型名单请求超时 |
| `UPSTREAM_UNREACHABLE` | 502 | 上游模型名单请求失败 |

上游模型名单由 [catalog handler](../internal/controlplane/adapters/httpapi/catalog.go) 获取并分类。[gateway 管理调用](../internal/controlplane/adapters/httpapi/gateway_routes.go)的 400/404/409 分别映射为 `INVALID_ARGUMENT`、`UPSTREAM_ALIAS_NOT_FOUND`、`CONFLICT`；通用 gateway 超时为 `504 INTERNAL`，不是 `UPSTREAM_TIMEOUT`。[容器 purge handler](../internal/controlplane/adapters/httpapi/container_routes.go) 直接发射 `CONFIRM_REQUIRED`。

## 适用边界与维护入口

- 该信封不包含 gateway health 的健康视图、gateway 原生管理错误或 Worker 私有协议错误。
- [前端类型](../web/src/api/types.ts) 由 OpenAPI 生成；[客户端](../web/src/api/client.ts) 在运行时解析信封，`ApiError.code` 为 `string | null`。
- [契约回归测试](../internal/controlplane/adapters/httpapi/errors_contract_test.go)读取真实 OpenAPI 枚举，校验 handler 与分类器实际输出；共有 `decodeError` helper 将同样的断言用于既有 HTTP 测试。

修改错误词表时同步契约与行为测试，并重生成前端类型，禁止手改生成物：

```sh
go test ./internal/controlplane/adapters/httpapi
npm --prefix web run gen:api
npm --prefix web test
npm --prefix web run build
```

CI 的 `verify` 运行 Go race、生成物漂移检查与 web 构建。
