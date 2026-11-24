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

在自己的项目目录创建 `custom-agent.json`。下面的定义可以直接运行。

```json
{
  "name": "project-assistant",
  "systemPrompt": "Help me understand and work on this project.",
  "skills": [],
  "packages": []
}
```

在该目录运行 `custom-agent` 进入原生 OMP 终端。需要 OMP 已配置的模型凭据。指定模型和推理档位可用 `custom-agent --model openai/gpt-6.1-terra:low`。通过 `custom-agent --inspect` 查看当前组合，或用 `custom-agent --prompt "Give me a short greeting."` 运行一轮。

同一工作区和 OMP 配置下，宿主沿用原生文件、终端、已启用连接、基础提示、项目上下文及审批。`systemPrompt` 和所选 Skill 正文追加到系统提示。`packages: []` 仍可使用原生工具。`--inspect` 不打开终端界面、不保存会话，按交互模式装配并分开列出原生工具和项目包工具，标注每个项目工具所属的包。工具重名时启动失败，诊断列出工具名和双方来源。

选择工具包时，把包放在定义旁边的 `tools/<id>/`，把 ID 加入 `packages`。把例如 `skills/project/SKILL.md` 的相对路径写进 `skills`。未选择工具包时可以省略 `tools/` 目录。只在可信项目中运行此命令，工具入口及其导入的代码继承本机进程的权限。

`--cwd` 指定工作区。`--profile` 和 `--pack-root` 可覆盖默认路径，显式相对路径以启动目录为基准。未传 `--pack-root` 时，工具目录取所选定义文件旁边的 `tools/`。

## 宿主开发检查

```sh
bun run start --help
bun run typecheck
bun test
```

测试使用临时资源根和回环 HTTP 模型夹具。OMP SDK 实际发送工具清单和参数 schema、解析 SSE、执行工具，并在后续模型请求中携带对应调用 ID 的结果。测试覆盖 A/B 工具和 Skill 选择、同一个包的会话状态隔离，以及宿主启动后才写入资源根的随机 ID 工具包。

## 运行 release-inspect

在 `agents/custom-agent` 下执行。将 `OWNER/REPO` 换成当前工作区对应的 GitHub 仓库。需要可用的 OMP 模型凭据，以及已登录 GitHub.com 的 `gh`。使用 `--model provider/model` 可以指定模型，使用 `--agent-dir` 可以指定 OMP 配置目录。

```sh
bun run start --profile examples/release-inspect.json --pack-root ../../packages/tools --cwd ../..
```

在终端中请 Agent 先用原生终端执行 `git rev-parse HEAD`，再用 `find_release` 查询 `OWNER/REPO` 和该完整 SHA，并报告匹配的 Actions run 链接。`--prompt` 在内存会话中执行一轮，按 OMP 的配置执行工具。需要交互审批的调用在 `--prompt` 模式下无法执行，请用交互终端审批。

## 原生终端与会话续接

从项目目录运行 `custom-agent`，也可显式传入 `--interactive`。启动时显示 profile、Skill、包、实际生效的工具和会话文件路径。需要审批的调用使用 OMP 原生界面。批准单次项目工具调用只授权该次调用，终端与其他工具各自按 OMP 的配置审批。

有一轮已记录的回复后，可退出并运行 `custom-agent --resume <session.jsonl>`。续接使用会话记录里的工作区及该工作区下的默认定义。若之前用了 `--profile` 或 `--pack-root`，再次传入对应选项。工作区已移动或失效时，恢复原目录或用 `--cwd` 启动新会话。资源缺失时补回诊断指出的文件，或用完整的 profile 重开。包比较覆盖目录内普通文件，包括本地辅助模块和数据文件，跳过 `.git` 与 `node_modules`。切换会话或工作区时请使用启动命令。

重开会创建新的工具实例。此前展示的审阅和未执行写入只保留在对话历史里。可以使用 OMP 的 `.` / `c` 快捷键继续对话。写入前仍须回读实际内容、重新审阅并明确确认。工具作者需要在工具内检查外部状态与待执行操作。

### 用真实终端复跑

在 `agents/custom-agent` 中执行 `bun examples/setup-review.ts --serve`。保留这个终端，记录输出的临时目录路径。回环夹具提供确定性模型响应，并记录 OMP 请求中的实际工具名。另开一个终端，从 `agents/custom-agent` 执行以下命令。把 `ROOT` 替换为输出的路径。

```sh
PI_CONFIG_FILES="ROOT/agent/approval.yml" bun run start --interactive --profile "ROOT/review.json" --pack-root "ROOT/packs" --cwd "ROOT/work" --agent-dir "ROOT/agent" --session-dir "ROOT/sessions" --model fixture-loopback/local-review
```

1. 输入 `review revised`，确认结果包含原文 `original` 和拟替换内容 `revised`。输入 `confirm`，在真正的 OMP 审批界面批准，检查 `ROOT/work/note.txt` 已更新。另做一轮 `review discarded` → `cancel` → `confirm`，批准后应显示 `review-required`，文件仍为 `revised`。
2. 输入 `review pending`，记录启动时显示的 JSONL 路径，用 `/exit` 或空白输入行的 Ctrl+D 退出。修改 `ROOT/packs/review-note/note.ts` 中的任意普通内容，例如加一行注释。用下方命令重开，确认显示 `packs changed: review-note`。输入 `continue`，应要求重新审阅。输入 `probe stale confirmation` 并在 OMP 界面批准，工具应返回 `review-required`，文件仍为 `revised`。
3. 用首条命令将 `review.json` 换成 `empty.json`。界面应显示原生工具，并显示 `Project pack tools: (none)`。输入 `review ignored`，回环模型应回复 `No review tools selected.`。也可将续接命令改用 `empty.json`，检查移除包的提示。

```sh
PI_CONFIG_FILES="ROOT/agent/approval.yml" bun run start --resume "SESSION_JSONL" --profile "ROOT/review.json" --pack-root "ROOT/packs" --agent-dir "ROOT/agent" --model fixture-loopback/local-review
```

## 编写 profile 与工具包

Profile 是包含 `name`、`systemPrompt`、`skills` 和 `packages` 的 JSON。`skills` 是从 profile 所在目录解析的相对文件路径。文件正文按列出顺序追加到系统提示。`packages` 列出资源根下要加载的包 ID。

每个包位于 `<pack-root>/<id>/`，通过 `manifest.json` 声明 `contractVersion: 1`、与目录一致的 `id`、相对模块路径 `entry`，以及 `tools`。每条工具声明包含 `name`、`description`、`approval`（`read`、`write` 或 `exec`）和 `inputSchema`（以 `type: "object"` 为根的 JSON Schema draft-07）。可参考 `packages/tools/release-inspect/manifest.json`。

入口导出 `createTools`。类型 `CreateTools` 位于 `packages/tool-contract/index.ts`。宿主在每个会话调用一次工厂，传入 `{ cwd, sessionId }`。工厂返回按声明名称索引的处理器，每个处理器接收 `(input, { id, signal })` 并返回可序列化的 JSON 值或其 Promise。把会话状态放在工厂闭包中。宿主用同一份清单 schema 向 OMP 描述工具并校验传给处理器的参数。

宿主先验证所有选中资源的清单与路径，再导入入口模块。工具和 Skill 必须来自可信目录。入口及其导入的代码在当前进程内执行，拥有宿主进程的权限。
