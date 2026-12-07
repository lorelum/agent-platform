# #475 候选验收

先准备隔离的候选 CP、resident-worker、OMP assets 和一个已授权、处于 running 的 OMP Worker。Worker 使用新签发的 Pod 叶子和只读 OMP 资产，`MODEL` 使用该 Worker 实例模型投影中的 `provider/model`。以下命令使用现有 API Bearer 对应账号自己的 Worker。准备 `AP_URL`、`AP_TOKEN`、`WORKER_ID`、`MODEL` 后运行 Bash 和 `jq`。`AP_TOKEN` 由操作者从受控凭据来源注入。

```bash
set -euo pipefail
api() {
  curl --silent --show-error --fail-with-body \
    -H "Authorization: Bearer $AP_TOKEN" -H 'Content-Type: application/json' "$@"
}
definition=handoff-summary
publish() {
  jq -n --arg model "$MODEL" --arg text "$1" \
    '{model:$model,systemInstructions:$text,tools:[]}' |
    api -X POST --data-binary @- "$AP_URL/v1/agent-definitions/$definition/versions"
}
submit() {
  jq -n --arg definition "$definition" --arg worker "$WORKER_ID" --arg input "$1" --arg key "$2" \
    '{definitionId:$definition,workerId:$worker,input:$input,requestKey:$key}' |
    api -X POST --data-binary @- "$AP_URL/v1/agent-runs"
}
key="handoff-$(date +%s)-$RANDOM"
text='已核对 staging 日志和告警。等待 Dana 确认备份。下班交接给 Riley。'
v1=$(publish '请按已完成、待处理、下一步整理工作记录。')
a=$(submit "$text" "$key-a")
replay=$(submit "$text" "$key-a")
jq -en --argjson a "$a" --argjson replay "$replay" '$a == $replay'
printf '%s\n' "$v1" "$a"
```

第一段结束后，由新进程使用输出的 `runId` 查询。轮询至 `succeeded`、`failed` 或 `unknown`。成功响应应包含实际 `revision`、`contentId` 和摘要。

```bash
curl --silent --show-error --fail-with-body -H "Authorization: Bearer $AP_TOKEN" \
  "$AP_URL/v1/agent-runs/$RUN_ID" | jq '{conversationId,runId,status,revision,contentId,report,failure}'
```

确认首条 Run 已绑定 revision 后，重新载入第一段中的函数定义，发布新版并提交两条输入。候选验证时使用独立、可重放的人工工作记录。

```bash
key="handoff-$(date +%s)-$RANDOM"
v2=$(publish '以「接班人」为标题，按已完成、待处理、下一步整理工作记录。')
submit '已确认 alpha 工单。待确认周二发布窗口。' "$key-alpha" &
alpha=$!
submit '已提交 bravo 测试。待回看周三错误率。' "$key-bravo" &
bravo=$!
wait "$alpha" "$bravo"
printf '%s\n' "$v2"
```

验收时只在候选网络截留并丢弃一次私网启动响应。请求送到已核验的原 Pod 后，等待 `runId=… status=ready` 和 `runId=… prompt_sent=1`，再断开派发连接。查同一个公开 `runId`，记录原 revision 和最终汇报。对照 Worker 日志的 Run ID、单次 `prompt_sent=1`、模型请求和本地历史。两条并行 Run 各自落在 OMP 状态卷 `agent-runs/<runId>/{work,history}`，报告内容须与各自输入一致。若替换 Pod 后原终态不可证，公开查询应返回 `unknown`，替换 Pod 上无第二次启动。

候选输出取证样式为实际的脱敏 C/R、revision、Pod UID、ready 时间、首条 prompt 数及汇报正文。日志和输出只保留人工验收输入及公开运行标识。

正式镜像离线冒烟由现有组合检查调用。单独复跑命令为 `bash workers/resident/test/bridge-image-smoke.sh "$RESIDENT_IMAGE" "$CODEX_ASSETS" "$OMP_ASSETS"`。覆盖独立 TLS 角色、错误 Pod UID、丢启动响应、零工具、并行 SDK 历史和原生 bridge。该夹具使用合成模型响应，候选真实模型的报告应另行留证。

## 候选实测记录

快照 `20e5324886e5` 的并发与版本演练使用公开 HTTP、实际 SQLite、`runworker`、WSL 中的 Linux Worker bridge、bubblewrap 0.12、Bun 和 OMP SDK 19.1.1，连接真实模型。Kubernetes 目标解析由隔离夹具提供。提交进程退出后，新进程读取到以下 `succeeded` 结果。

| 合成案例 | C / R 前缀 | 实际 revision / 内容 SHA 前缀 | ready / prompt 次数 | 汇报中的已完成、待处理、下一步 |
| --- | --- | --- | --- | --- |
| Alpha | `94047958…` / `443aba3f…` | `1` / `594d324c…` | 1 / 1 | `amber-index` / `orchid-review` / `tulip-release` |
| Beta | `cd8c0459…` / `4050cf93…` | `1` / `594d324c…` | 1 / 1 | `cobalt-catalog` / `indigo-audit` / `violet-rollout` |
| Gamma | `b75e4d1e…` / `975f5454…` | `2` / `39b54e81…` | 1 / 1 | `maple-cleanup` / `birch-approval` / `cedar-handoff` |

Alpha/Beta 的模型流同时在途，模型请求工具数量均为零，各自有独立的 SDK history JSONL 和空 work 目录。同键同输入返回原 C/R，变更输入返回 `409`。

### 正式 resident-worker 丢失启动响应

使用快照 `20e5324886e5` 的正式 Dockerfile 构建 resident-worker 镜像，镜像 ID 为 `sha256:21ddcd579a20c0db9c940920573ec3b9aad785d69c822f4140a8e345a12b30f8`。容器通过默认 `resident-start` 和 supervisord 启动，`worker-bridge`、`agent-runtime` 均为 `RUNNING`。正式 OMP 资产卷 `/opt/agents` 的 `RW=false`。

C/R `18a85f4e…` / `9100ee56…` 绑定 revision `2`。真实 mTLS `POST` 一次。Worker 各记录一次 `ready` 和 `prompt_sent` 后，故障注入 RoundTripper 扣下启动响应。CP 对原 R 发出四次 `GET`，API 与 SQLite 均记录 `succeeded`。真实模型收到一次请求，工具数为零。SDK 历史保留一个会话和一条用户输入，work 目录有零个文件。合成汇报为 `Completed quartz-audit / Pending mica-review / Next flint-signoff`。

旧 OMP CLI 在同一容器从只读资产运行，版本为 `omp/19.1.1`，真实模型请求返回 `LEGACY-CLI-OK (reference AP475-CLI-8c2f951ad071)`。临时取证文件为 `worker-formal.log`、`accept-cp-formal.log` 和 `model-formal-events.jsonl`。

验收使用 Docker 独立 Worker 和候选 CP 代码验收进程。Kubernetes 目标解析与故障注入由隔离夹具提供。正式 CP 部署与实际 Kubernetes 供给仍待验证。
