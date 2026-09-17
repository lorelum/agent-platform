# @agent-platform/web

AgentPlatform 运维控制台（issue #137，网关写面由 #144 放开）：vite + react +
typescript（`strict: true`），只连 Go 编排面（control-plane）。定位为**运维者**的
查看与操作面——容器管理、catalog profile CRUD 与按容器激活、网关查看 + 全局上游
切换；**不含任何会话/对话功能**。

## 命令

```bash
npm ci
npm run gen:api     # 由 ../openapi/openapi.yaml 重新生成 src/api/types.ts（契约变更后必跑，生成物入库）
npm run typecheck   # tsc --noEmit（app + node 两 tsconfig）
npm run build       # typecheck + vite build（产物 dist/，不入库）
npm run dev         # vite dev server（默认 :5173）
```

## dev 联调通路（port-forward + vite proxy）

control-plane 常驻化为集群内 ClusterIP（`agents/control-plane:8090`，ADR 0008），
本机 dev 走 port-forward，零架构变更：

```bash
# 终端 1：把控制面 Service 转发到本机 8090
kubectl -n agents port-forward svc/control-plane 8090:8090

# 终端 2：启动 dev server（vite.config.ts 已把 /v1 代理到 http://localhost:8090）
cd web && npm run dev
```

浏览器打开 http://localhost:5173 ，输入管理员 token（集群 Secret
`control-plane-secrets` 的 `api-token` 值）登录。

页面代码只使用相对路径 `/v1`（同源无 CORS）；生产静态托管形态由
ADR 0008 的公网暴露后续另行决策。

## 凭证边界

token 存 localStorage——**仅作为本期 port-forward 运维联调的凭证持有方案**；
公网部署前必须另行处理凭证存储、XSS 防护与登出策略（#137 非目标，挂靠
ADR 0008 后续）。

## 结构

```
src/
  api/
    types.ts        openapi-typescript 生成物（禁手改，CI preflight job 校验漂移）
    client.ts       fetch wrapper：Bearer 注入 + ErrorResponse 统一解析 + 401 全局登出
    endpoints.ts    端点封装（响应解析纪律按端点区分：204/text/health-503）
  pages/            Login / Containers / ContainerDetail / Catalog / Gateway
  router.tsx        极简 hash 路由（不引入路由库）
  auth.ts           token 持有（localStorage）
  ui.tsx            手写共享组件（横幅/徽章/对话框/字段）
  styles.css        手写样式（不引入 UI 组件库）
```

## 纪律（issue #137 非目标，反向验收）

- 不调用任何会话端点（session / threads / steer / interrupt / stream / message / approval）。
- 网关写端点仅 `PUT /gateway/config` 与 `POST /gateway/probe`（#144 显式反转 #137：
  上游编辑 + 独立探测 + 切换前二次确认）；metrics 仍不接入。
- 202 异步操作（release / purge / catalog 激活）只展示"已受理"，不自动轮询。
