# 自定义 Agent 本地宿主

需要 Bun 1.4.4 或更新版本。宿主锁定 OMP SDK 19.1.1。

```sh
cd agents/custom-agent
bun install --frozen-lockfile
bun run start --help
bun run typecheck
bun test
```

测试使用临时资源根和回环 HTTP 模型夹具。OMP SDK 实际发送工具清单和参数 schema、解析 SSE、执行工具，并在后续模型请求中携带对应调用 ID 的结果。测试覆盖 A/B 工具和 Skill 选择、同一个包的会话状态隔离，以及宿主启动后才写入资源根的随机 ID 工具包。

## 运行 release-inspect

在 `agents/custom-agent` 下执行。将 `OWNER/REPO` 和 `FULL_COMMIT_SHA` 换成可访问的 GitHub 仓库和完整 SHA。需要可用的 OMP 模型凭据，以及已登录 GitHub.com 的 `gh`。使用 `--model provider/model` 可以指定模型，使用 `--agent-dir` 可以指定 OMP 配置目录。

```sh
bun run start --profile examples/release-inspect.json --pack-root ../../packages/tools --cwd ../.. --prompt "Use find_release for OWNER/REPO at FULL_COMMIT_SHA. Summarize the matching runs."
```

CLI 在一个内存会话中处理一条提示并输出最终答复。`--cwd` 是工具收到的工作目录。宿主默认使用 OMP 的 `always-ask` 审批策略，会拒绝需要交互确认的 `write` 和 `exec` 调用。若本次运行授权所选包的所有工具，可显式传入 `--allow-write-exec`。

## 原生终端与会话续接

把单提示示例的 `--prompt "..."` 换成 `--interactive` 即可启动 OMP 原生交互。启动时显示 profile、Skill、包、实际生效的工具和会话文件路径。也可用 `--inspect` 查看组合。交互中的写入和执行工具使用 OMP 审批界面。

有一轮已记录的回复后，可退出并传入 `--resume <session.jsonl>`，同时指定本次使用的 `--profile` 和 `--pack-root`。打开旧会话使用会话记录里的工作区。工作区已移动或失效时，恢复原目录或用 `--cwd` 启动新会话。资源缺失时补回诊断指出的文件，或用完整的 profile 重开。包比较覆盖目录内普通文件，包括本地辅助模块和数据文件，跳过 `.git` 与 `node_modules`。请通过启动命令切换会话或工作区。

重开会创建新的工具实例。此前展示的审阅和未执行写入只保留在对话历史里。必须回读实际内容并重新审阅，再明确确认。工具作者需要在工具内检查外部状态与待执行操作。

### 用真实终端复跑

在 `agents/custom-agent` 中执行 `bun examples/setup-review.ts --serve`。保留这个终端，记录输出的临时目录路径。回环夹具提供确定性模型响应，并记录 OMP 请求中的实际工具名。另开一个终端，从 `agents/custom-agent` 执行以下命令。把 `ROOT` 替换为输出的路径。

```sh
bun run start --interactive --profile "ROOT/review.json" --pack-root "ROOT/packs" --cwd "ROOT/work" --agent-dir "ROOT/agent" --session-dir "ROOT/sessions" --model fixture-loopback/local-review
```

1. 输入 `review revised`，确认结果包含原文 `original` 和拟替换内容 `revised`。输入 `confirm`，在真正的 OMP 审批界面批准，检查 `ROOT/work/note.txt` 已更新。另做一轮 `review discarded` → `cancel` → `confirm`，批准后应显示 `review-required`，文件仍为 `revised`。
2. 输入 `review pending`，记录启动时显示的 JSONL 路径，用 `/exit` 或空白输入行的 Ctrl+D 退出。修改 `ROOT/packs/review-note/note.ts` 中的任意普通内容，例如加一行注释。用下方命令重开，确认显示 `packs changed: review-note`。输入 `continue`，应要求重新审阅。输入 `probe stale confirmation` 并在 OMP 界面批准，工具应返回 `review-required`，文件仍为 `revised`。
3. 用首条命令将 `review.json` 换成 `empty.json`，输入 `review ignored`。界面应列出空工具集合，回环模型返回 `No tools selected.`。也可将续接命令改用 `empty.json`，检查移除包的提示。

```sh
bun run start --resume "SESSION_JSONL" --profile "ROOT/review.json" --pack-root "ROOT/packs" --agent-dir "ROOT/agent" --model fixture-loopback/local-review
```

## 编写 profile 与工具包

Profile 是包含 `name`、`systemPrompt`、`skills` 和 `packages` 的 JSON。`skills` 是从 profile 所在目录解析的相对文件路径。文件正文按列出顺序追加到系统提示。`packages` 列出资源根下要加载的包 ID。

每个包位于 `<pack-root>/<id>/`，通过 `manifest.json` 声明 `contractVersion: 1`、与目录一致的 `id`、相对模块路径 `entry`，以及 `tools`。每条工具声明包含 `name`、`description`、`approval`（`read`、`write` 或 `exec`）和 `inputSchema`（以 `type: "object"` 为根的 JSON Schema draft-07）。可参考 `packages/tools/release-inspect/manifest.json`。

入口导出 `createTools`。类型 `CreateTools` 位于 `packages/tool-contract/index.ts`。宿主在每个会话调用一次工厂，传入 `{ cwd, sessionId }`。工厂返回按声明名称索引的处理器，每个处理器接收 `(input, { id, signal })` 并返回可序列化的 JSON 值或其 Promise。把会话状态放在工厂闭包中。宿主用同一份清单 schema 向 OMP 描述工具并校验传给处理器的参数。

宿主先验证所有选中资源的清单与路径，再导入入口模块。工具和 Skill 必须来自可信目录。入口及其导入的代码在当前进程内执行，拥有宿主进程的权限。
