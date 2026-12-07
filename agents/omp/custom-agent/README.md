# Paseo 自定义 OMP Agent

在运行 Paseo daemon 的机器上准备插件。使用 Node.js 24、Bun 1.4 和 Paseo 0.17.4 或更新版本，在 `agents/omp/custom-agent` 运行 `npm ci --ignore-scripts` 和 `npm run prepare`。`prepare` 记录该机器的 Bun 运行入口路径。

用 Paseo 桌面客户端连接目标主机，在「设置 → 目标主机 → 插件」中开启插件。把插件在 **daemon 主机上**的绝对路径填入「插件来源」，点「安装插件」并确认 `ap-omp` 正在运行。Paseo 会通过该主机的现有连接加载客户端界面。插件以 daemon 的用户权限运行。

插件与 `agents/omp/resident` 的常驻镜像资产分开。`server/` 解析本机定义并适配 Paseo，`runtime/` 用 OMP SDK 装配与运行会话。若已经从旧 `agents/omp/resident/custom-agent` 路径安装，待会话空闲后将安装来源切换到新目录；仅重载旧来源不会切换路径。

把 [`agent.yml` 模板](examples/agent.yml)复制到 daemon 主机的 `~/.ap-omp/agents/<id>/<revision>/`。填写与目录一致的 ID 和版本，选择原生 `models.yml` 中的模型，并在旁边创建指令文件。已有 `agent.yaml` 扩展名也可使用；两者同时存在时优先读取 `agent.yml`。

在目标主机的工作区点击「自定义 Agent」，从侧边菜单选定义版本。窄窗口可从工作区的「⋯」菜单打开。选择后直接进入新的聊天标签页。原生会话仍通过「新建 Agent」创建。

无法读取的定义会在选择器里显示对应的错误，其他版本仍可启动。安装项、装配文件和模型的可用性在打开会话时核对。

Paseo 0.17.4 的「+」菜单只能把插件入口作为面板标签页打开，不支持插件子菜单。因此定义选择器使用工作区操作菜单，不创建中间标签页。

会话空闲时可在输入框切换思考强度和权限模式。`permissionMode` 可设为 `always-ask`（默认，写入和执行前确认）、`write`（执行前确认）或 `yolo`（完全访问）。本机 OMP 的工具规则仍然生效。

`contextWindow` 可选，单位为 token。省略时沿用模型的上下文窗口，设置时可缩小本会话上限。输入框的上下文窗口显示 OMP 报告的用量和上限。

输入 `/compact` 手动调用 OMP 的上下文压缩；自动压缩继续遵循原生 `config.yml`。重新打开原 Paseo 会话即可继续，运行器使用该会话绑定的定义版本和 OMP 历史。`/assembly` 显示已装配的 Skill、启用的自定义工具和已连接的 MCP，不列出 `bash`、`read` 等原生工具。

`agent.yml` 直接选择原生工具 `read`、`write`、`edit`、`bash`；Skill、自定义工具和 MCP 通过 `~/.ap-omp/assembly/assembly.yml` 登记后按 ID 选择。`instructions` 的相对路径以 Agent 版本目录为基准。Skill 正文仅在被选中时加入系统指令；把 `SKILL.md` 和其辅助文件放在同一个目录。

输入 `/` 会列出当前会话的 Skill、自定义工具和 MCP 工具。`/skill-…` 接收任务描述。`/tool-…` 和 `/mcp-…` 只接收 JSON 对象，例如 `{"sku":"lamp"}`；空参数按 `{}` 处理。OMP 校验参数、按会话规则审批并直接执行。命令及已结束的工具结果保存在 OMP 历史中，用于重放 Paseo 时间线，与模型上下文分开。自然语言请求直接发到聊天。

自动和手动调用共用 OMP 的会话工具表。装配模块只把指定工具交给 OMP，命令不会自己连接 MCP 或执行模块。将来接入平台配置时，由平台提供经过环境授权的目录条目，Agent 版本仍按 ID 选用，运行时沿用同一条装配路径。

```yaml
# ~/.ap-omp/assembly/assembly.yml，由 daemon 主机管理员维护
skills:
  stock-card-v1:
    path: skill/stock-card-v1/SKILL.md
    files: [format.md]
customTools:
  render_report: tool/report-v1/index.ts
mcp:
  docs:
    from: omp-native
    server: company-docs
    # file: mcp.json  # 默认值；也可显式选择 .mcp.json
  local-helper:
    type: stdio
    command: node
    args: [mcp/local-helper/server.mjs]
    envFrom:
      HELPER_TOKEN: AP_OMP_HELPER_TOKEN
  remote:
    type: http
    url: https://docs.example.invalid/mcp
    headersFrom:
      Authorization: AP_OMP_DOCS_AUTHORIZATION
```

相对资产路径和显式 stdio `cwd` 以 `assembly.yml` 所在目录为基准；未指定 `cwd` 时也从该目录启动。已登记的路径可以指向外部资产。自定义工具模块使用 OMP SDK 的默认导出工厂，工具名须与目录 ID 一致。`headersFrom` 和 `envFrom` 填 daemon 环境变量名，HTTP `Authorization` 对应完整请求头值。

Skill 和自定义工具可用 `path` 加 `files` 声明影响行为的辅助文件，`files` 相对于入口文件所在目录。会话绑定入口内容、辅助文件的相对位置和内容。整组移动后仍可使用同一资产。原生 MCP 的连接参数也纳入绑定，已有环境变量和请求头的值可以轮换。

`omp-native` 只读取原生配置目录中指定文件的指定 `mcpServers` 条目，支持 stdio、HTTP、SSE 的连接配置。它独立于原生 OAuth 登录状态及其他 MCP 文件。Agent 以目录 ID 选择服务，并指定该服务 `tools/list` 返回的原始工具名。空清单有效。

装配资产缺失、内容与会话绑定不一致或加载失败时，插件停用受影响的 Skill 或工具，其余能力可以继续使用。一个 MCP 连接失败时停用该服务的工具，一个 MCP 工具未公布时只停用该工具。原因见打开会话时的时间线提示或 `/assembly`。恢复原资产后重新打开会话即可启用。首次打开时缺失的资产没有会话绑定，登记完成后可新开会话使用。

`agent.yml` 或系统指令改动仍需新建版本。旧插件只保存整份摘要，首次恢复必须通过原摘要校验，随后自动改用逐项绑定。迁移旧目录前，请先用新版插件打开要保留的会话。

装配清单控制 OMP 的调用边界。文件系统、网络和进程权限由运行环境控制。启用 `bash` 时，它仍可启动本机进程、访问可读文件或连接可达服务。要禁止从 shell 使用未授权的能力，需要通过独立身份或沙箱隔离工具代码和凭据，并限制网络访问。只给受信管理员保留 `assembly.yml` 和工具代码的写权限。Windows 可在原生 `config.yml` 中将 `shellPath` 指向 Git Bash。

关闭聊天界面或断开客户端连接时，daemon 继续当前轮。Paseo 归档和 daemon 关闭会结束运行器，结构化工具调用和普通轮次都遵循这个生命周期。重新打开可从已落盘的 OMP 历史续聊。独立执行需要明确任务 ID、审批等待、取消权限和副作用恢复语义，才能将执行交给独立进程。

每个会话使用独立的 Bun 运行器和选中的 MCP。运行器在 25 秒内未就绪时会关闭并报告错误。归档会等待 MCP 清理。若中断请求在 1 秒内未得到确认，插件会强制终止运行器，Linux worker 同时回收该运行器会话内的 stdio MCP 进程组。重开可从已落盘的历史继续。Paseo 请求重放时，插件从 OMP 会话文件恢复对话、工具和压缩记录。

打开工作区选择器时，插件为该工作区预热一个 Bun 进程。进程在用户选择版本后装配会话，未使用时在 15 秒后回收。创建会话时只刷新选中模型的 provider 目录。

模型和会话设置默认读取 daemon 主机上的 `~/.omp/agent/config.yml` 和 `models.yml`，并沿用该目录的 OMP 模型登录。可通过 daemon 进程的 `AP_OMP_NATIVE_DIR` 指定其他原生配置目录。自定义会话历史和模型缓存保存在 `~/.ap-omp`。发布新版时新建版本目录并递增 `revision`，原会话保存原版本及内容摘要。

### 旧版独立 daemon Worker

上述插件适用于加载目录插件的独立 Paseo daemon。Central 管理的 Worker Host 通过 [AP 会话契约](../../../contracts/agent-run/v1/paseo.md) 提供自定义会话入口。旧版独立 daemon Worker 从 `/opt/agents/omp/custom-agent` 加载 `ap-omp`。

定义和装配分别放在现有 OMP PVC 的 `/var/lib/omp-state/ap-omp/agents/<id>/<revision>/` 和 `assembly/assembly.yml`。维护者交付受信工具及定义文件，发布新版时保留旧版本目录。自定义历史、blobs 和会话文件登记也保存在 `ap-omp/`，运行缓存与日志留在容器内。模型配置和登录沿用 worker 的原生 OMP 投影与数据库。MCP 登记使用 `from: omp-native`，引用环境已准入的投影服务 ID。stdio 环境值按字面传递，HTTP 凭据只发往配置端点的 origin。

回退前在同一个 Paseo Host 禁用 `ap-omp`，然后按完整镜像候选流程切换。保留 OMP 和 Paseo 的原 PVC 及 Paseo 身份 Secret。再次使用含插件的候选时，重新启用原安装即可访问保留的会话。
