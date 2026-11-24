# 自定义 Agent 本地宿主

需要 Bun 1.4.4 或更新版本。宿主锁定 OMP SDK 19.1.1。

## 安装与项目启动

在 AgentPlatform checkout 中安装依赖并注册命令。

```sh
cd agents/custom-agent
bun install --frozen-lockfile
bun link
bun pm bin -g
```

将 `bun pm bin -g` 输出的目录加入 `PATH`。`bun link` 直接指向 checkout，移动 checkout 后需要重新执行。

在项目中创建定义文件，并用 `custom-agent --profile ./custom-agent.json` 显式选择。裸启动直接沿用 OMP 设置和资源发现规则，即使当前目录存在 `custom-agent.json`。显式 profile 沿用 OMP 模型、审批设置和项目上下文，其 MCP、插件、扩展工具与 Skills 由定义选装。

```json
{
  "name": "project-assistant",
  "systemPrompt": "Help me understand this project.",
  "nativeTools": ["read", "grep"],
  "mechanisms": [],
  "skills": [],
  "packages": [],
  "plugins": [],
  "mcp": [],
  "workflows": []
}
```

- `name`、`systemPrompt`、`skills`、`packages` 必填。显式 profile 的基础工具是 `read`、`grep`；`nativeTools` 替换这份列表。选装 `lsp` 或 `irc` 用 `mechanisms`；要让模型调用 `lsp`，同时列入 `nativeTools`。SDK 自身仍管理会话控制能力。
- `skills` 选择定义旁的相对文件路径；宿主把正文追加给模型，并注册所选 Skill。`plugins` 选择定义旁的本地 OMP 扩展模块入口（`.ts`、`.mts`、`.js`、`.mjs`）；不解析市场插件或扫描目录。`mcp` 条目形如 `{"file":"connections.json","servers":["local-notes"]}`，只连接该 JSON 的 `mcpServers` 中明确选择并启用的名字。使用 OMP 支持的 stdio/HTTP/SSE 配置。
- `packages` 选择 `tools/<id>/` 或 `tools/<id>/<version>/` 中的工具包；前者用字符串 ID，后者用 `{"id":"notes","version":"1.0.0"}`。`--pack-root` 可覆盖 `tools/`。`--cwd` 选工作区；命令行相对路径以启动目录为基准。
- `custom-agent --inspect [--profile <file>]` 模拟交互装配，列出实际工具、所选资源和工作流入口，不进入 TUI。`--model <provider/model[:effort]>` 和 `--agent-dir` 按 OMP 规则使用。工具重名、资源缺失或不支持的配置会报错。

### 原生 OMP 续接

`custom-agent` 默认进入原生 OMP TUI；`--profile` 创建显式装配的会话。启动时显示可续接的 JSONL 路径。退出后，运行 `custom-agent --resume <session.jsonl>`，不再传 `--profile` 或 `--pack-root`。会话使用原工作区、原 profile 定义及其修订；改动或删除定义文件不会重新选装。若已选的 Skill、工具包、插件入口、MCP 配置或工作流内容发生变化，恢复原资源后再重开，或用新定义创建新会话。工作区移动或消失时，不允许用另一个目录冒充原工作区。

## Workflow Quote 与 Workflow Run

显式 profile 中设置 `"workflows":[{"id":"save-object","version":"1.0.0"}]`，在定义旁提供 `workflows/save-object/1.0.0/manifest.json`：

```json
{
  "contractVersion": 1,
  "id": "save-object",
  "version": "1.0.0",
  "entry": "entry.ts",
  "toolName": "start_save_object",
  "description": "Review and save one object",
  "inputSchema": {
    "type": "object",
    "properties": {"target": {"type": "string", "minLength": 1}},
    "required": ["target"],
    "additionalProperties": false
  },
  "tools": [{"pack":"notes","version":"1.0.0","name":"save_object"}]
}
```

包到位后不用重发宿主。新版本用新目录发布并保留旧版本；Workflow Run 固定其启动时的工作流与依赖包内容摘要，旧 Run 不会改用新版本。依赖的实现代码和本地模块随包交付，不从外部位置加载未固定版本的实现。依赖走 `<pack-root>/<pack>/<version>/`，只在另行选装到 `packages` 时才对模型直接可见。工作流内部不支持原生/MCP 工具或标为 `exec` 的包工具。

入口导出 [`AdvanceWorkflow`](../../packages/workflow-contract/index.ts)：`advance(input, checkpoint, event, ctx)`。可以调用 `ctx.read(name, input)` 执行当前权限允许的已声明只读工具；返回 `waiting`（理由及检查点）、`write`（准确的工具、参数和检查点）、`succeeded`（可核实结果）或 `failed`（理由）。输入、检查点和结果必须是 JSON。写入工具通过 `createRecoveryHandlers` 导出相应只读回查函数；它按写入的稳定调用 ID 与参数识别同一个远端对象，返回 `{found:false}` 或 `{found:true,result}`。仅凭对象名称不足以证明它来自该次操作。发生异常或进程退出后，宿主只回查，不会重发已记录为提交中的写入；找不到证据时保持待核实。

模型调用具名工具 `start_save_object` 或用户显式启动都会得到 `runId`。在 TUI 输入以下命令；命令由宿主处理，不发送给模型：

```text
workflow start start_save_object {"target":"draft"}
workflow list
workflow get <runId>
workflow continue <runId>
workflow approve <runId> <proposalId>
workflow reject <runId> <proposalId>
```

输入 `继续` 或 `continue`：没有待推进 Run 时沿用 OMP 对话；只有一个时推进它；多个时列出候选供选择。普通继续不会批准写入。`workflow approve` 在 OMP 界面显示绑定版本和实际操作参数，确认后只批准这一项；改动后的提案需要重新确认。关闭确认对话不改变 Run；`workflow reject` 终止当前提案且不写。OMP 拒绝策略与 Plan Mode 仍会阻止写入。包和插件是受信代码而非沙箱；Workflow 的批准不限制原生 `bash`、其他工具或同一 OS 用户进程，须按需要禁用其他写入路径。

非交互入口支持 `start`、`list`、`get`、`continue`，不接受批准和拒绝。新会话启动时，stderr 输出需保存的 JSONL 路径，stdout 输出 Run 状态。`--prompt` 在带显式 profile 时也创建可续接会话。查询已结束的 Run 返回原结果。Run 状态存于会话产物目录的本地 SQLite；重开时保留 JSONL 和对应产物目录。Run 归原 OMP Session ID 与真实工作区，一个本地 Run 的同一步只有一个进程能推进。

```sh
custom-agent --profile ./custom-agent.json --workflow 'start start_save_object {"target":"draft"}'
custom-agent --resume <session.jsonl> --workflow 'get <runId>'
```

## 工具包与开发检查

工具包的 `manifest.json` 声明 `contractVersion: 1`、`id`、入口 `entry` 和 `tools`。工具声明包含 `name`、`description`、`approval`（`read`、`write` 或 `exec`）和根类型为 `object` 的 JSON Schema draft-07。入口导出 [`CreateTools`](../../packages/tool-contract/index.ts) 工厂，接收 `{cwd, sessionId}`，返回按工具名索引的处理器。处理器接收 `(input, {id, signal})`，返回 JSON 或其 Promise。工作流写入工具还须导出 `createRecoveryHandlers`。工具包、插件与其导入的代码继承宿主的本机权限；不运行不受信包。

```sh
cd agents/custom-agent
bun run typecheck
bun test
bun run start --help
```

测试使用临时包、临时工作区、离线回环模型和多个 Bun 进程，覆盖具名工具真实发送与调用、A/B 装配、固定版本、重开、本地丢回执及竞争推进。
