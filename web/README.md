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

- **常驻环境**：名称/ID、生命周期与 Agent 服务端筛选、游标分页；独立创建页；详情仅保留概览、Agents 与诊断。Agents 内提供 Codex 模型目录与 OMP 配置应用及状态证据；Codex 在当前 worker 卡片内直接确认并应用，不再选择 worker 或打开应用弹窗，沿用中断确认、模型名单核对与按 operationId 回读。两类配置的刷新入口均在卡片右上角；OMP 快照信息桌面端一行三列。诊断日志默认读取最近 20 行。概览原生入口显示为不可点击、可复制的 `tcp://<服务端已验证主机>:443`，不作为网页打开；不再提供维护与运行通道 tab、重复 OMP 快照校验块。
- **Agent 配置**：`#/agent-config/codex` 与 `#/agent-config/omp`。创建/保存位于页面右上角，不再悬浮；保存不自动应用。模型映射按条目自适应排列，编号与删除操作集中在条目标题区。思考等级以胶囊呈现，输入后回车添加，也可逐项移除；默认值必须在声明内。上游目录仅提供模型 ID，不能据此识别或验证推理档位。导入来源随关联上游同步；协议默认槽在来源选项中直接显示对应组名，不另加提示行。
- **OMP 编辑**：原样编辑 `config.yml` / `models.yml`，保留注释与未知字段，拒绝非法或多文档 YAML。默认脱敏；显示/导出真实凭据须显式操作。遮罩占位符保留原凭据；清空或删除凭据字段会移除对应 Secret。
- **模型网关**：独立三协议默认上游、共享预置组、目录探测与诊断。新建与编辑分开，同名新建不覆盖；编辑时 key 留空保留原值，不回显旧 key。不同组可以使用相同凭据；默认槽只在唯一匹配时标注组名，否则显示“无法唯一确定”。保存组不更新默认槽。模型目录成功不等于推理或工具兼容通过；写结果未知时只提供读取核对，不自动重放。
- **运行资产**：登记常驻候选组合、管理临时执行镜像。登记候选不会更新现有环境；镜像发布与真实冒烟仍须在登记前完成。
- **任务环境**：镜像 digest 与依赖映射登记、准入结果查询及重新准入；失败时不替换既有环境。

预置组 API：`POST /v1/gateway/upstreams/{alias}` 新建（201，同名 409），`PATCH` 同一路径编辑（200，不存在 404）。编辑字段缺省或 null 保留原值，显式空字符串拒绝；原 PUT 创建/覆盖入口已删除。网关管理面对应 `/admin/upstreams/{alias}` 的 POST/PATCH，CP 与网关需配套升级，步骤见运维手册。

YAML 映射校验由 `src/yaml.ts` 供环境创建、详情及 OMP 编辑器共用；OMP 默认文档直接保留在编辑器内，不再单设 `src/omp/` 目录。

`202` 只表示受理。OMP/Codex 应用通过同一 `operationId` 回读本次状态；等待本次证据时不沿用上次成功结果，查不到记录不判定成功，部分失败与结果未知分别显示，写操作不自动重试。站内离开编辑页、关闭未保存候选与替换编辑内容使用应用确认弹窗；导入替换只有确认后才更新草稿，取消保留原内容。弹窗及其操作区沿用当前主题表面色；刷新或关闭浏览器仍由浏览器提供离开保护。主题图标与文字属于同一个选择按钮，折叠导航时仍可通过图标打开。

视觉样式集中在 `src/styles.css` 的浅深主题 token，页面专用布局保留在 `src/pages/*.css`。保留原有中性黑白灰基调，通过字号、间距和轻量表面层级突出主次，避免大面积重字重。名称 hover 使用轻位移、不加下划线；tab 选中态使用下划线而不是实心背景，并遵循减少动效偏好。下拉选项的勾选标记紧靠左侧标签，避免尾部勾号造成额外空白。状态标签保留语义图标，协议名称不加装饰图标。不引入组件库依赖或远程字体。调整时同时核对深浅主题、键盘焦点和窄屏布局。

编辑、应用、探测、删除等列表行操作统一采用“图标 + 文字”，使用现有 Phosphor 图标与 14px 图标尺寸。常驻环境的详情入口保持单独箭头，不显示文字。

浏览器 favicon 使用 `src/assets/project-favicon.svg`，轮廓取自现有 AP 标识，收紧内部留白以便小尺寸显示，白底保证浅深色浏览器标签均可辨认；Vite 构建后使用带内容哈希的资源路径。侧栏继续使用原有 PNG Logo。

凭据安全、恢复边界与操作步骤见[运维手册](../docs/acceptance/ops-runbook.md)，HTTP 契约见 [OpenAPI](../openapi/openapi.yaml)。本地无集群联调不能替代真实供给、Secret 写入、原生 reload、网关更新与任务准入验收。
