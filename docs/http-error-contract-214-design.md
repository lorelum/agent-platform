# Issue #214：control-plane HTTP 错误码契约对齐设计

- 日期：2026-10-03
- 状态：词表方案已由仓库所有者确认；实现与本地验证完成，CI 结果见实施 PR
- 基线：`origin/main` / `81e8989`
- 对齐任务：#214；实施任务：#216

## 1. 范围与决策门

#214 是对齐单，明确要求先确认词表处理结论，再建立小型实施任务。仓库所有者已明确批准第 3 节词表方案，并确认四个失效声明没有额外兼容保留承诺；该结论已记录到 #214，之后创建实施单 #216 并开展 TDD 与生成物更新。

本轮只修正 CP Error.code 的封闭枚举与实际响应不一致，不新增功能、不调整 status/message/traceId、不改变 gateway 管理错误词表或 IPC session.error，不实施 #208/#212。不引入契约平台或生产端错误常量框架。

## 2. 已读取的真源与代码链路

仓库 AGENTS.md、README.md、OpenAPI Error/ErrorResponse 与复用 response、HTTP 路由及测试、web 客户端及生成脚本、CI verify/preflight；ADR 0001（HTTP 契约唯一源）、0006/0013（release/restart/purge 语义）、0010/0011（预置上游与组管理边界）。#208/#212 当前均为 OPEN 对齐任务，尚无已批准的新实现契约，本方案不提前按其未来状态删代码。

issue 创建/更新时间为 2026-10-03T08:42:43Z，基线仍为 issue 引用的 81e8989。本任务依据自包含 issue 和仓库契约，无外部设计链接依赖；不凭记忆假定外部设计已确认兼容策略。

### 2.1 通用错误链

`Server.Handler -> 路由/认证/参数校验 -> writeAPIError -> apiErrorResponse`。

领域/基础设施失败：`handler -> writeMappedAPIError -> classifyAPIError -> writeAPIError`。分类依赖 errors.Is/errors.As，wrapped typed errors 必须保持分类；未知错误仍为 500 INTERNAL。

所有结构化信封由 errors.go 输出，字段 code/message/status/traceId，Content-Type 为 application/json，X-Trace-ID 与 body.traceId 相同。

### 2.2 上游错误链

`GET /v1/catalog/upstream-models -> handleUpstreamModels -> UpstreamFetcher.FetchUpstreamModels -> k8s typed errors -> classifyAPIError`。

`GET /v1/gateway/upstreams -> handleGatewayUpstreams -> ListUpstreamGroups -> 同类错误映射`。

`gateway 组写入/删除/改名/激活 -> gatewayclient -> gatewayclient.Error -> classifyAPIError`：404 映射 UPSTREAM_ALIAS_NOT_FOUND；400 INVALID_ARGUMENT；409 CONFLICT；gateway 通用 504/503/其它失败仍按现状映射 INTERNAL，不能在本单擅自改成上游模型专属 code。

### 2.3 直接漏项与消费者

`DELETE /v1/containers/{id} -> handlePurge -> confirm 缺失 -> 400 CONFIRM_REQUIRED`。OpenAPI 操作描述已明确该 code，但全局 enum 漏掉它。

`openapi/openapi.yaml -> npm run gen:api -> web/src/api/types.ts`。web ApiError.code 当前是 string|null，解析器读取错误信封，不穷举上述四个闲置值；修正生成类型不要求改 client.ts 的运行时容错策略。

### 2.4 不属于信封的边界

Paseo vhost 反向代理的 http.Error/plaintext 响应不是 CP JSON API ErrorResponse；gateway health 的 503 脱敏健康视图也不是错误信封。不要为了枚举测试改这些响应。HTTP 路由、探针、日志等只对实际产生的结构化错误信封核对词表。

## 3. 全量词表提案

审计覆盖 server.go、container_routes.go、catalog.go、gateway_routes.go 的直接 writeAPIError，以及 errors.go 的所有 classifyAPIError 分支。实际发射共 15 个不同 code，现有 enum 12 个，其中 4 个没有生产发射点，7 个实际 code 未声明。

| code | 当前发射/状态 | 提议 | 依据 |
| --- | --- | --- | --- |
| INVALID_ARGUMENT | 参数/请求格式 400、方法拒绝 405；gateway 400 映射 | 保留 | 有真实 handler 和映射路径 |
| UNAUTHORIZED | token 未配置/错误、登录拒绝 401 | 保留 | 认证真实消费者 |
| NOT_FOUND | 路由/资源不存在 404 | 保留 | handler 与 storage.ErrNotFound |
| CONFLICT | storage/数量限制/gateway 组冲突 409 | 保留 | 多条生产路径 |
| INVALID_STATE | purge/restart、会话状态拒绝 409 | 保留 | 非会话消费者仍存在，#208 不足以删除 |
| MODEL_UNAVAILABLE | ErrUnsupportedFramework 422 | 保留 | 容器创建非会话用途仍在 |
| CONFIG_INVALID | 配置/目录/idle policy 无效 422 | 保留 | 当前真实发射；#208 不导致全码失效 |
| INTERNAL | 未知错误 500；依赖不可用 503；部分代理失败 502/504 | 保留 | 不合并或重新解释既有失败分类 |
| CONFIRM_REQUIRED | purge confirm 缺失 400 | 新增 | container_routes.go；OpenAPI 操作描述已有承诺 |
| UPSTREAM_ALIAS_NOT_FOUND | 未定义 alias 404 | 新增 | k8s sentinel 和 gatewayclient 404 两种入口 |
| UPSTREAM_NOT_CONFIGURED | 上游凭据未配置 503 | 新增 | k8s.ErrUpstreamConfigMissing |
| UPSTREAM_AUTH_FAILED | 上游鉴权失败 502 | 新增 | k8s.ErrUpstreamAuth |
| UPSTREAM_ENDPOINT_UNSUPPORTED | 上游不支持 models 502 | 新增 | k8s.ErrUpstreamUnsupported |
| UPSTREAM_TIMEOUT | models 请求超时 504 | 新增 | k8s.ErrUpstreamTimeout |
| UPSTREAM_UNREACHABLE | models 上游不可达 502 | 新增 | k8s.ErrUpstreamUnreachable |
| TOKEN_ROTATING | 无生产发射点 | 删除（已确认） | 随 v1 契约 6b4d568 加入；未找到轮换实现或保留兼容依据，非目标禁止补功能 |
| FORBIDDEN | 无生产发射点 | 删除（已确认） | 当前 Bearer 认证用 UNAUTHORIZED，不存在额外授权层；仓库未找到继续声明的兼容依据 |
| SESSION_BUSY | 无生产发射点 | 删除（已确认） | 无 HTTP 发射/消费者；#208 会话退役方向不支持未来占位，不触及 IPC 错误词表 |
| RATE_LIMITED | 无生产发射点 | 删除（已确认） | 无 CP 限流实现/消费者；gateway 数据面限流不归 CP Error 枚举，禁止借本单新增限流 |

以上删除理由不是“grep 无结果就删除”：已核对当前生产分支、前端消费、仓库 ADR 和引入历史。仓库证据只能说明未找到兼容承诺，不能证明不存在仓库外消费者；仓库所有者已确认没有额外保留承诺。删除会收窄生成的 TypeScript union，属于声明契约变更，但不会改变现有服务运行时响应。

## 4. 与并行任务的边界

- #208：保留 INVALID_STATE/MODEL_UNAVAILABLE/CONFIG_INVALID 等非会话发射码；删 SESSION_BUSY 不是退役实现，不删除 session 路由/IPC/storage。
- #212：CP 调用方仍区分 alias 不存在、未配置、鉴权拒绝、不支持、超时、不可达；之后由迁移实施单维护新 gateway 错误到同一 CP code/status 的映射。本轮不增加 gateway 能力，也不改变 gatewayclient 当前通用错误分类。
- 不改 deploy、不增加 RBAC/密钥权限；日志、脱敏行为不变。
- 不需新架构 ADR：这是既有 HTTP 信封的声明校正；四项删除结论应由对齐单承载，而非假借架构决策确认。

## 5. 小型实现方案（已实施）

预计文件范围：

1. `openapi/openapi.yaml`：Error.code 改为上述 15 项；按多行 enum 便于审查；简短说明词表描述当前 CP 发射码，不是未来能力清单。保持操作响应状态及信封字段不变。
2. `web/src/api/types.ts`：只用 web 的 npm run gen:api 重生成，禁止手改。
3. `internal/http/errors_contract_test.go`：测试侧从真实 OpenAPI 读取 components.schemas.Error.properties.code.enum；使用已有直接依赖 sigs.k8s.io/yaml 做窄字段解析，缺失/空/重复 enum 显式失败，不引入新依赖或生产读取 OpenAPI。
4. `internal/http/server_test.go`：复用 decodeError，对实际错误信封添加 enum 成员、非空 message、application/json、body/status、X-Trace-ID/body.traceId 一致性断言。扩展共有 helper 能覆盖现有 handler 测试，而不是复制一份“正确 code 常量集”。
5. 必要时补 catalog/gateway 既有测试中的缺失代表用例；不调整 fake 的权限或把底层行为测试替换为恒成功 stub。HTTP 边界错误注入复用既有 fetcher/gateway fake，测试真实路由和实际分类函数。

## 6. 回归策略与验收映射

### 6.1 先失败后修复

先提交测试工作区改动但保留旧 YAML：现有 upstream-models handler 六类错误及 purge 无 confirm 用例经过 enum 校验，应对真实发射的未声明码失败；保存失败输出，再改契约并重生成。不得把故障复现退化为两个手抄常量集合相等。

### 6.2 行为覆盖

- 真实 HTTP handler：六个上游错误逐一断言原 status/code/message/envelope；alias 非法仍 400 INVALID_ARGUMENT；未装配仍 503 INTERNAL。
- 真实 purge handler：无 confirm 400 CONFIRM_REQUIRED；错误 confirm 400 INVALID_ARGUMENT；非法状态仍 409 INVALID_STATE。
- classifyAPIError 表驱动：所有 sentinel（包含 fmt.Errorf + %w 包装）、gateway 400/404/409/503/504/其它及 ErrNotConfigured、未知错误。断言实际 writeMappedAPIError 输出，再校验 enum。尤其锁定 gateway 通用 timeout 仍 INTERNAL，不能混为 upstream timeout。
- 复用既有认证、配置、资源不存在、方法拒绝、生命周期测试，覆盖其真实 HTTP 错误信封；不要为了“100% code 消费”增加产品能力。
- 保留四项与否由已确认清单断言控制，避免闲置词表无依据回流。该断言只能约束已批准的失效码删除结论，不代替行为验证。

### 6.3 验证命令与归属

- 本地 HTTP 聚焦：`go test ./internal/http`（先红后绿），实施者负责。
- Go 全量：`go test ./...`、`go build ./cmd/...`、`go vet ./...`，实施者负责。
- Web：`npm ci`、`npm run gen:api`、`npm run build`（内含 typecheck），实施者负责。
- 本地生成确定性：首次生成后记录 types.ts 哈希，再运行 gen:api 并比较哈希；diff 只含预期 enum。未提交时不能误用 git diff --exit-code 将计划内生成改动当成漂移。
- CI：verify 负责 go test -race 等既有检查；preflight 负责 gen:api、生成物已跟踪/无漂移、web build。Windows race 不可用时明确标为 CI 待验证，不虚报本地通过。
- 验收清单：全量发射审计见第 3 节；闲置枚举理由与 #208 协调见第 3/4 节；状态/信封/#212 语义见第 2/4/6 节；真实发射回归见第 6.1/6.2 节；生成和验证归属见第 5/6.3 节；先确认后实施见第 1 节。

## 7. 实施与验证证据

词表结论已确认并记录到 #214；实施单 #216 在确认之后创建。生产 Go 文件、IPC、gateway.yaml、deploy 与依赖锁文件均未修改。

- 测试先红：保留旧 YAML 运行 `go test ./internal/http -run 'TestHTTPHandlerErrorContract|TestMappedAPIErrorContract|TestRetiredAPIErrorCodes' -count=1`，测试因六个真实上游 handler 发射和 purge CONFIRM_REQUIRED 未声明而失败，四个失效声明也被检出；不是编译失败或常量集合比较充当复现。
- 修正契约后，`go test ./internal/http -count=1` 通过。
- 新增测试覆盖 24 种映射情形的未包装/`%w` 包装两种形式（48 子用例），以及 8 个真实 HTTP handler 子用例。共有 decodeError helper 使既有 handler 错误测试同样校验真实 OpenAPI enum、JSON 类型、message/status/traceId 与 X-Trace-ID。
- `go test ./...`、`go build ./cmd/...`、`go vet ./...` 全部通过。
- web `npm ci`、两次 `npm run gen:api`、`npm run build`（内含 typecheck）通过；两次生成 types.ts 的 SHA256 均为 `5466755DFAB321CDB6CC9F1380CAF4C4FAA6064AEC16C5DEE5934E6DC2A77D29`。生成物仅修改 Error.code union 及其描述。
- Windows 本地未运行 race；Linux CI 的 verify 仍负责 `go test -race ./...`。已提交生成物漂移由 preflight 核对。
- ADR 判定：`not-needed`。没有新的跨模块边界、运行时语义、持久化或发布兼容策略决策；只补齐已存在发射码并移除经批准的无消费者声明，取舍由 #214 的自包含对齐结论承载，引用 ADR 0001 的契约单一真源原则。
- 密钥扫描：运行仓库现有 scan-secrets.sh，扫描本轮 5 个文件，无发现；`git diff --check` 通过。
- PR 前自审：生产运行时 diff 为空；测试侧新增单一契约读取/断言 helper，无新依赖，无生产状态/接口/分支扩张；核对信封与错误映射、权限/脱敏、生成物、CI 与变更范围，未发现本次改动的 must-fix。不是独立代理复核。
- 范围外风险：npm audit 报告既有 dev 依赖链 `openapi-typescript -> @redocly/openapi-core -> minimatch -> brace-expansion@2.1.4` 有 1 个 high；本次 package-lock.json 未改，不夹带依赖升级，审计提示不计为本轮新增漏洞。

PR 负责交付实现单 #216，并引用 #214 对齐结论；CI 状态与最终审查以 PR 为准。本设计不声称 #208/#212 已实施，也不声称已进行生产集群验收或发布。
