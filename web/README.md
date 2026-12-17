# 运维控制台

React / TypeScript strict / Vite，使用 React Router、TanStack Query、Base UI 和 CodeMirror。只访问 control-plane，不提供原生聊天或会话治理。

## 开发与验证

```bash
npm ci
npm run gen:api     # CP OpenAPI 变更后生成 src/api/types.ts，随契约提交
npm test            # Vitest 回归（配置编辑、并发冲突、导航保护与 YAML 同步）
npm run typecheck   # TypeScript 严格检查
npm run build       # 类型检查与生产构建，dist 不入库
npm run dev         # :5173，/v1 代理到 localhost:8090
```

- 本地联调集群控制面可使用 `kubectl -n agents port-forward svc/control-plane 8090:8090`。
- 页面只访问同源 `/v1`；开发代理保留浏览器 `Host`，**不得开启 `changeOrigin`**，否则写请求的同源校验会拒绝请求。
- 面向支持 `Promise.withResolvers()` 的现代浏览器；TypeScript 目标为 ES2022 并额外声明该 API。

## 源码布局

```text
src/
├─ api/          基础 HTTP 客户端（client.ts）与 OpenAPI 生成类型（types.ts，禁止手改）
├─ shared/       通用组件、编辑离开保护、YAML 校验（yaml.ts）与认证设施
├─ features/
│  ├─ environments/    常驻环境列表/创建/详情（概览、Agents、资源、诊断）、连接弹窗与生命周期
│  ├─ assembly/        Codex/OMP 原生配置、Skills、用户指令、MCP、Plugin/Hook、外部 CLI（GitHub/Lark）与公共资源库
│  ├─ custom-agents/   自定义 Agent Profile/版本、逐 Worker 分配、定时/事件自动化与 Run 结果
│  ├─ executions/      临时任务环境、准入与执行详情
│  ├─ gateway/         独立三协议默认上游、预置组管理与目录探测
│  ├─ runtime-assets/  常驻完整候选 JSON 登记与 Pi 执行镜像映射
│  └─ Accounts.tsx     个人账号与管理员用户管理
├─ App.tsx       路由装配、角色门禁与查询缓存
└─ styles.css    浅深主题 token 与共享基础样式
```

## 生产部署

控制台在 CP 镜像构建阶段编译并内嵌到 Go 控制面二进制中，由同一 CP 端口提供静态资源，不运行 Node，也不新增前端服务。可通过集群内 Service 或 `kubectl -n agents port-forward svc/control-plane 8090:8090` 后访问 `http://127.0.0.1:8090/`。首页不缓存，带内容哈希的静态资源长期缓存，`/v1` 沿用既有鉴权与 JSON 错误信封。

## 管理会话与权限边界

- **本地账号会话**：通过 `POST /v1/auth/login` 使用用户名和密码登录，签发 8 小时 `HttpOnly`、`SameSite=Strict` cookie（HTTPS 下同时设置 `Secure`）；`GET /v1/auth/session` 读取当前身份，`DELETE /v1/auth/session` 服务端撤销并清 cookie。管理 Bearer 仅供 API/脚本使用，不能用于网页登录或兑换 cookie。
- **进程内会话与失效**：会话保存在 CP 进程内存中（上限 256），CP 重启、过期、改密、重置或禁用账号均需重新登录。cookie 写请求校验 `Origin` 匹配请求 scheme/Host，反代须透传外部 `Host` 与 `X-Forwarded-Proto`。
- **首次改密强制门禁**：管理员创建或重置普通账号生成一次性随机临时密码（仅在当前弹窗显示一次，不缓存到存储）。持临时密码登录后固定进入个人账号页，必须修改为新密码并重登，待改密期间服务端仅放行会话查询、改密与注销。
- **角色与资源隔离**：
  - 管理员专属入口：`/gateway`、`/runtime-assets`、`/execution-environments`、`/users`；在环境列表可通过「我的环境 / 全部环境（管理）」切换个人与维护上下文。
  - 普通用户可访问个人隔离范围的 `/environments`、`/agent-config/codex`、`/agent-config/omp`、`/skills`、`/instructions`、`/mcp`、`/plugins`、`/external-cli`、`/custom-agents`、`/account`。
- **浏览器存储边界**：`localStorage` 仅存主题和侧栏偏好；OMP 明文凭据、连接密码弹窗内容与未保存草稿仅留当前内存，关闭弹窗或退出即清除。

## 关键交互契约

- **环境详情结构**：分为「概览 / Agents / 资源 / 诊断」四个 Tab。原生配置（Codex/OMP）在 Agents 页；Skills、用户指令、MCP、Plugin/Hook 在「资源」页；连接信息弹窗按需拉取地址（去掉协议前缀的 `<host>:<port>` 与 SSL 提示）和独立连接密码。
- **候选 JSON 登记**：「运行资产 → 常驻运行组合」预填当前候选 JSON，换版本时粘贴发布 CI 产出的完整 `resident-candidate.json` 原文，下方只读展示镜像与 `gh`/`Lark`/`MCP`/`Plugin`/`Worker Terminal`/`Worker Skills` 能力标签。登记候选不自动滚动已有实例。
- **异步状态与草稿保护**：`202` 仅表示受理，不代表就绪、投影或原生采用；写操作结果未知时要求刷新核验，不自动重放。表单编辑与导入替换带未保存离开保护；OMP 编辑器保留原 YAML 注释与未知字段，默认脱敏，显式操作才查看/导出明文。

HTTP 契约真源见 [control-plane.yaml](../contracts/http/control-plane.yaml)，账号初始化、凭据安全与恢复操作见[运维手册](../docs/operations/ops-runbook.md)。本地无集群联调不能替代真实供给、Secret 写入、原生 Reload、网关更新与任务准入验收。
