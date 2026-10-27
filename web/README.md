# 运维控制台

React / TypeScript strict / Vite，使用 React Router、TanStack Query、Base UI 和 CodeMirror。只访问 control-plane，不提供聊天或会话治理。

## 开发

```bash
npm ci
npm run gen:api     # OpenAPI 变更后生成 src/api/types.ts，提交生成物
npm test            # 配置编辑、并发冲突、导航保护与 YAML 同步回归
npm run build       # 类型检查与生产构建，dist 不入库
npm run dev         # :5173，/v1 代理到 localhost:8090
```

本地联调可用 `kubectl -n agents port-forward svc/control-plane 8090:8090`。页面只访问同源 `/v1`；开发代理保留浏览器 Host，不能开启 `changeOrigin`，否则写请求的同源校验会拒绝请求。

## 生产部署

控制台在 CP 镜像构建阶段编译，静态资源由同一 CP 端口提供，不运行 Node，也不新增前端服务。沿用 `kubectl -n agents port-forward svc/control-plane 8090:8090` 后访问 `http://127.0.0.1:8090/`；无需启动 Vite。生产入口仍是集群内 Service，不新增公网暴露。

CP/网关按不可变镜像 tag 与 GitOps 流程配套升级；发布前完成 CI 镜像冒烟。首页不缓存、带内容哈希的资源长期缓存，`/v1` 继续使用原鉴权和 JSON 错误响应。

## 管理会话

- 使用管理 token 登录后，由服务端签发 8 小时 HttpOnly、SameSite=Strict cookie；HTTPS 请求同时设置 Secure。token 不再保存在浏览器存储中，启动时清除旧的 `ap-console-token`。
- `POST /v1/auth/login` 建立会话，`GET /v1/auth/session` 查询会话，`DELETE /v1/auth/session` 在服务端撤销并清除 cookie。
- 会话仅保存在当前 CP 进程中，最多 256 个；重启、过期或管理 token 变更后需重新登录。浏览器 cookie 写请求必须携带与请求 scheme/Host 完全匹配的 Origin；入口代理须保留外部 Host，并正确设置 `X-Forwarded-Proto`。
- 脚本继续使用 Bearer 管理 token，不要求 Origin；执行入口凭据不因管理会话获得额外权限。退出或收到 401 后，控制台清空查询缓存并返回登录页。
- localStorage 仅保存主题和侧栏偏好；OMP 明文凭据和编辑草稿仅留在当前页面内存中。

## 页面

- **常驻环境**：名称/ID、生命周期与 Agent 服务端筛选、游标分页；独立创建页；详情分为概览、配置、维护与诊断。Agent 与 IPC 摘要取自列表响应，不逐行拉详情。Paseo 入口只使用服务端返回的已验证地址。
- **Agent 配置**：`#/agent-config/codex` 与 `#/agent-config/omp`。模板保存、应用到运行环境、整组更新是不同操作；保存不自动应用。
- **OMP 编辑**：原样编辑 `config.yml` / `models.yml`，保留注释与未知字段，拒绝非法或多文档 YAML。默认脱敏；显示/导出真实凭据须显式操作。遮罩占位符保留原凭据；清空或删除凭据字段会移除对应 Secret。
- **模型网关**：独立三协议默认上游、共享预置组、目录探测与诊断。新建与编辑分开，同名新建不覆盖；编辑时 key 留空保留原值，不回显旧 key。不同组可以使用相同凭据；默认槽只在唯一匹配时标注组名，否则显示“无法唯一确定”。保存组不更新默认槽。模型目录成功不等于推理或工具兼容通过；写结果未知时只提供读取核对，不自动重放。
- **运行资产**：登记常驻候选组合、管理临时执行镜像。登记候选不会更新现有环境；镜像发布与真实冒烟仍须在登记前完成。
- **任务环境**：镜像 digest 与依赖映射登记、准入结果查询及重新准入；失败时不替换既有环境。

预置组 API：`POST /v1/gateway/upstreams/{alias}` 新建（201，同名 409），`PATCH` 同一路径编辑（200，不存在 404）。编辑字段缺省或 null 保留原值，显式空字符串拒绝；原 PUT 创建/覆盖入口已删除。网关管理面对应 `/admin/upstreams/{alias}` 的 POST/PATCH，CP 与网关需配套升级，步骤见运维手册。

YAML 映射校验由 `src/yaml.ts` 供环境创建、详情及 OMP 编辑器共用；OMP 默认文档直接保留在编辑器内，不再单设 `src/omp/` 目录。

`202` 只表示受理。OMP/Codex 应用通过同一 `operationId` 回读本次状态；查不到记录不判定成功，部分失败与结果未知分别显示，写操作不自动重试。离开编辑页会提醒未保存更改；主题、侧栏与窄屏导航统一处理。

凭据安全、恢复边界与操作步骤见[运维手册](../docs/acceptance/ops-runbook.md)，HTTP 契约见 [OpenAPI](../openapi/openapi.yaml)。本地无集群联调不能替代真实供给、Secret 写入、原生 reload、网关更新与任务准入验收。
