# 首次自定义 Agent Run 指南

本指南带你使用公开版本的内置能力，在已部署好的常驻 Worker 上完成第一次自定义 Agent Run，拿到通过 `save_result` 生成并持久化的 Markdown 结果文件，最后验证 `Release → Wake` 下的工作区与产物持久性。

---

## 先分清两种执行面

在开始前，先明确 AgentPlatform 常驻 Worker 上的两条执行路径，避免选错入口或误判隔离边界：

| 执行面 | 典型用途 | 可见文件与网络边界 |
| --- | --- | --- |
| **Paseo 原生交互会话**（Codex / OMP） | 直接修改代码仓库、运行测试、git 操作与日常交互式开发 | 直接工作在 Worker 的持久 `/workspace` 目录 |
| **自定义 Agent Run**（`ap-custom/v2`） | 按固定配置通过 API、定时计划或事件规则执行可重复任务并交付 Markdown 结果 | 使用每会话独立的 `/run/agent/work` 工作目录，**不挂载常驻 Worker 的 `/workspace`**。Agent Runner 按配置访问模型服务；原生工作区工具在独立且断网（`--unshare-net`）的沙箱内执行；Web 检索及其他外部能力按对应工具与配置边界工作 |

因此，如果你需要直接分析或修改 `/workspace` 中的代码仓库，请走 Paseo 原生交互会话；如果你需要把结构化输入交给固定配置的 Agent 整理、审阅并稳定产出一份可下载的 Markdown 交付物，则使用本文的自定义 Agent Run。

公开版本默认能力目录（[`custom-runtime.json`](../../internal/workercontract/customruntime/custom-runtime.json)）包含原生工具与 `save_result`（当前结果文件支持 Markdown），不预置业务 Skill、MCP 或官方业务预设。

---

## 前置条件

1. 已按[自托管部署指南](self-hosting.md)部署好 `control-plane` 与 `llm-gateway-v2`，并完成管理员初始化、候选登记、模型上游配置与创建 Worker 所需的必选接入（GitHub 授权 + OMP 模型配置）。
2. **账号归属一致**：本指南的 API 调用使用管理自动化 Bearer（`CONTROL_PLANE_TOKEN`），控制面固定将其绑定到**初始化管理员账号**，不会代其他普通账号执行。为保证资源归属一致，请使用初始化管理员账号完成下方 Worker 创建、自定义 Agent 创建与分配。
3. 已使用初始化管理员账号创建一个**同时启用 OMP 与 AP Custom** 的常驻 Worker，状态为 `running` / `healthy`。
   - 注意：**AP Custom 必须在创建 Worker 时勾选，创建后无法补开。**
4. 准备好管理自动化 Bearer Token（写入 `control-plane-secrets` 的 `api-token`）与控制面地址（例如经 `kubectl -n "${NAMESPACE}" port-forward svc/control-plane 8080:8080` 转发后的 `http://127.0.0.1:8080`）。

---

## 1. 创建个人自定义 Agent 配置

使用初始化管理员账号登录 Web 控制台，进入「配置与接入 → 自定义 Agent」，点击新建个人配置并填写以下必填项：

- **名称**：`Change Brief`
- **模型**（必填）：按 `provider/model` 格式填写，且须与目标 Worker 所选 OMP 模型配置中的提供商和模型一致（例如 `openai/gpt-5.2`，请替换为你的实际配置）。
- **系统指令**（必填）：可直接复制以下示例：
  ```text
  你是变更简报助手。请阅读每次输入中提供的变更或排障素材，不要编造未提供的事实，提炼出「变更摘要、影响面、验证检查项、回滚注意点」四个部分，并在结束前调用 save_result 工具将最终 Markdown 简报保存为 change-brief.md。
  ```
- **原生工具（`nativeTools`）**：按需勾选 `read`、`write`（在当前会话独立的 `/run/agent/work` 内读写草稿）。
- **平台工具（`tools`）**：勾选 `save_result`。
- **工具策略（`toolPolicies`）**：将 `save_result` 明确设为 **`allow`**。
  - **关键点**：经 `POST /v1/agent-runs`、定时计划或事件规则发起的 Run 始终以**无人值守模式**执行，无法等待人工点审批；如果策略保留为 `ask`，工具调用会被直接拒绝。

保存后，Web 会自动生成唯一配置 ID（形如 `agent-<uuid>`，不能手工自定义名称作为 ID）。进入该配置详情页，**复制标题下方显示的完整配置 ID**（后续作为 `DEFINITION_ID`）。

---

## 2. 将配置分配到目标 Worker

仍在 `Change Brief` 详情页，将其**分配**给前置条件中创建的 OMP + Custom Worker（`ctr-<hex12>`）。

分配仅建立控制面与该 Worker 的运行关联，不会重启 Worker，也不会立刻触发 Run。

---

## 3. 通过 API 发起一次 Run

当前首次自定义 Agent 一次性 Run 通过 `POST /v1/agent-runs` 提交（`requestKey` 用于幂等重放，相同 `requestKey` + 相同参数会返回原回执）：

```bash
CP_URL="http://127.0.0.1:8080"
DEFINITION_ID="<从配置详情页标题下方复制的 agent-...>"
WORKER_ID="<ctr-xxxxxxxxxxxx>"
REQ_KEY="first-run-$(date +%s)"

RECEIPT=$(curl -fsS -X POST "${CP_URL}/v1/agent-runs" \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{
    \"definitionId\": \"${DEFINITION_ID}\",
    \"workerId\": \"${WORKER_ID}\",
    \"requestKey\": \"${REQ_KEY}\",
    \"input\": \"请整理以下本次发布变更，生成面向值班同学的变更简报并调用 save_result 保存为 change-brief.md：\\n1. 网关 Watch 410 时重置游标并重列，避免忙循环；\\n2. accounts-init 剥离 stdin 开头 UTF-8 BOM；\\n3. 自托管清单拆分 control-plane-pvc.yaml 适配 WaitForFirstConsumer。\\n请输出：变更摘要、影响面、验证检查项、回滚注意点。\"
  }")

echo "${RECEIPT}"
```

接口返回 `202 Accepted`，包含 `conversationId` 与 `runId`：

```json
{
  "conversationId": "00000000-0000-0000-0000-000000000000",
  "runId": "11111111-1111-1111-1111-111111111111"
}
```

---

## 4. 轮询状态并下载 Markdown 结果文件

使用上一步拿到的 `runId` 查询运行状态：

```bash
RUN_ID="<上一步返回的 runId>"

curl -fsS \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  "${CP_URL}/v1/agent-runs/${RUN_ID}"
```

按返回的 `status` 与 `artifacts` 判断下一步：

| 返回状态 | 处理方式 |
| --- | --- |
| `accepted` / `dispatching` / `running` | 仍在执行，稍后继续轮询 |
| `failed` / `unknown` / `cancelled` | 停止轮询，检查响应中的 `failure` 详情、模型网关上游及目标 Worker 状态 |
| `succeeded` 且 `artifacts` 非空 | 使用其中的 `artifactId` 下载结果文件，并记录 `sha256` |
| `succeeded` 但 `artifacts` 为空 | 本次 Run 未登记有效结果附件。检查模型是否调用 `save_result`、工具策略是否为 `allow`、调用参数与执行结果是否正常；必要时通过 `GET /v1/agent-runs/{runId}?refreshArtifacts=true` 重新读取附件索引 |

当 `status` 为 `succeeded` 且 `artifacts` 非空时，通过 API（或在控制台 Run 详情页直接点击下载）取回原始 Markdown 文件：

```bash
ARTIFACT_ID="<响应体 artifacts 中的 artifactId>"

curl -fsS \
  -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
  "${CP_URL}/v1/agent-runs/${RUN_ID}/artifacts/${ARTIFACT_ID}" \
  -o change-brief.md

sha256sum change-brief.md
cat change-brief.md
```

核对 `change-brief.md` 的内容是否完整对应传入的 3 条变更素材（摘要、影响面、检查项、回滚点），且 `sha256sum` 与 `GET /v1/agent-runs/${RUN_ID}` 响应中该附件的 `sha256` 一致。

---

## 5. 验证 `Release → Wake` 持久化

最后核对 AgentPlatform 的持久卷保证——释放算力后再次唤醒，工作区与历史结果文件均保持完整一致：

```bash
NAMESPACE="agent-platform" # 若部署在自定义命名空间，同步替换
```

1. 在目标 Worker 工作区写入一个临时标记文件：
   ```bash
   kubectl -n "${NAMESPACE}" exec "deploy/${WORKER_ID}" -- sh -c 'echo persist-ok > /workspace/.ap-first-run-check'
   ```
2. 在控制台对该 Worker 执行 **Release**（释放），确认其 Deployment 缩容为 `0` 副本，对应 PVC 保留为 `Bound`。
3. 执行 **Wake**（唤醒），等待新 Pod 进入 `running` / `healthy`。
4. 核对两项数据均完整保留：
   - 工作区标记文件仍在：
     ```bash
     kubectl -n "${NAMESPACE}" exec "deploy/${WORKER_ID}" -- cat /workspace/.ap-first-run-check
     ```
   - 重新下载第 4 步的结果附件，确认字节内容与唤醒前完全一致：
     ```bash
     curl -fsS -H "Authorization: Bearer ${CONTROL_PLANE_TOKEN}" \
       "${CP_URL}/v1/agent-runs/${RUN_ID}/artifacts/${ARTIFACT_ID}" \
       -o change-brief-after-wake.md
     cmp -s change-brief.md change-brief-after-wake.md && echo "artifact-intact"
     ```
5. 验收完成后删掉 `/workspace/.ap-first-run-check` 与本地临时文件。

---

## 下一步

- **自动化调度**：在控制台进入 `Change Brief` 详情页的「自动化」标签，为其配置定时计划（Schedule）或事件规则（Event Rule）。
- **在 Paseo 中查看并续聊**：若已启用 `components/paseo-central` 并连接 Paseo 客户端，可以在对应 Worker Host 中打开同一段 `conversationId` 查看历史并继续对话（详见 [Central ↔ AP 会话契约](../../contracts/agent-run/v1/paseo.md)）。
- **完整文档与协议**：见 [文档导航](../README.md)、[控制面 OpenAPI](../../contracts/http/control-plane.yaml)、[CP ↔ Worker Agent Run 协议](../../contracts/agent-run/v1/protocol.md) 与 [常驻环境与 Paseo 运维](../operations/resident-and-paseo.md)。
