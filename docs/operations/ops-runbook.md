# 运维手册总入口与日常命令

> 以下命令在具备集群访问权限的运维环境执行；HTTP 契约真源为 [control-plane.yaml](../../contracts/http/control-plane.yaml)，本手册用于日常运维与故障核验，不替代契约。

## 运维专题导航

| 主题 | 文档 |
| --- | --- |
| 常驻镜像候选、整组更新、Central/Worker Bridge 证书、AP Custom、数据保留与 `--adopt-worker` 恢复 | [常驻环境与 Paseo 运维](resident-and-paseo.md) |
| OMP、GitHub OAuth、Lark CLI、Skills、用户指令、MCP、原生 Plugin/Hook 与公共资源库 | [装配与外部集成运维](assembly-and-integrations.md) |
| 本地账号初始化/恢复、管理 Bearer 轮换、用户启停与多用户资源归属迁移 | [账号与资源归属运维](accounts-and-access.md) |
| LLM 网关三协议/预置组运维、Pi 临时执行环境准入与 Execution 限额/清理 | [网关与临时执行运维](gateway-and-executions.md) |
| AP Sandbox 自托管部署、代理要求、黑盒验收与外部 HTTP 接入指南 | [AP Sandbox 部署与接入指南](sandbox.md)（执行域清单与现场探针见 [deploy/self-hosted/sandbox/README.md](../../deploy/self-hosted/sandbox/README.md)） |
| CP SQLite 迁移演练、跨版本存储升级与备份回退 | [控制面存储升级与恢复](storage-upgrades.md) |

---

## 依赖与镜像漏洞

- Dependabot dependency graph 与 alerts 用于发现依赖漏洞；`.github/dependabot.yml` 默认关闭常规版本升级 PR，安全更新需经过 PR 与 CI 检查，禁止自动合并。
- 常驻基座、Codex 与 OMP 资产均保留标准 `package.json` / `package-lock.json` 供漏洞识别；Pi 镜像冒烟直接比对锁文件实际 CLI 版本。Pi musl 负向冒烟默认从 `mirror.gcr.io` 拉取固定 digest，镜像源不可达时可通过 `MUSL_IMAGE` 指定同一 digest 的可达镜像源。
- Dependabot 告警不等于线上实际运行版本，也不覆盖镜像系统包漏洞。合并依赖更新后，必须按发布流程重建镜像、经外部 GitOps/静态清单更新 CP/网关，并登记常驻候选后显式更新实例，才能修复线上环境。

## 访问控制面 API

```bash
TOKEN=$(kubectl -n agents get secret control-plane-secrets -o jsonpath='{.data.api-token}' | base64 -d)
CP=$(kubectl -n agents get svc control-plane -o jsonpath='{.spec.clusterIP}')
BASE="http://${CP}:8090"   # Service 8090 → 容器 8080；非集群节点可先 kubectl port-forward

# 健康冒烟：
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/healthz"
```

## 容器生命周期（ADR 0006）

### 创建（202 异步供给）

新环境至少选择一个 Agent（默认 `["codex","omp"]`），**必须携带 `Idempotency-Key` 请求头**并指定已授权的 `githubConfigId`；包含 Codex 时必传匹配当前 Responses 上游的 `catalogProfileId`，包含 OMP 时必传 `ompConfigId`：

```bash
# 每次独立创建生成一次；响应未知时复用原键与原请求体
OP_KEY=$(uuidgen)
curl -fsS -X POST \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $OP_KEY" \
  -d '{
    "name": "dev-worker",
    "agents": ["codex", "omp"],
    "githubConfigId": "<authorized-github-config-id>",
    "catalogProfileId": "<codex-catalog-profile-id>",
    "ompConfigId": "<omp-config-id>"
  }' "$BASE/v1/containers"

# 观察 Pod 就绪：
kubectl -n agents get pods -l worker=<containerId>
```

首次供给直接校验 Kubernetes 创建返回的不可变 Paseo 密码与身份 Secret；遇到同名创建冲突才重读并核验。仅当确认需要 AP 自定义 Agent 能力时，在包含 OMP 的创建请求中显式开启 Custom（创建后不可变更）。

### 列表与状态

```bash
# GET /v1/containers 为游标分页接口，以下仅展示当前页；
# next_page_token 非空时，以 page_token 参数继续查询，并保持其他过滤条件不变。
curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers" \
  | jq '{items: [.items[] | {id, name, status}], next_page_token}'
```

生命周期状态（见 [control-plane.yaml](../../contracts/http/control-plane.yaml)）：

| 状态 | 运维含义 |
| --- | --- |
| `creating` | 创建或唤醒已受理，等待资源就绪与 IPC 握手 |
| `running` | Kubernetes 就绪且运维 IPC 已握手，不代表装配或模型推理成功 |
| `released` | Scale 0 停止算力，Deployment、Service、PVC 与专属 Secret 全保留 |
| `failed` | 生命周期操作失败，按详情 `failureReason` 核查处置（如 `object_missing` 需人工核对） |
| `deleting` | `purge` 执行中或失败残留的瞬态；完成后容器行删除（GET 返回 404，同名与幂等键释放），残留行重入 `purge` 幂等补完清理（[ADR 0013](../adr/0013-purge-delete-container-row.md)） |

### release（停算力；幂等）

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/release"
# 已 released 再调 → 202（幂等）；对 deleting 残留行调 → 409
```

自动 idle 回收已退役（[ADR 0017](../adr/0017-retire-automatic-idle.md)），停止算力一律显式调用 `release`。

### 唤醒（wake）

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/wake"
# released → creating (202)；creating (202) / running (200) 幂等；failed/deleting → 409；missing → 404
# 操作锁忙返回 409 CONFLICT，未提交受理，读取详情后重试
```

`202` 后由唯一 reconciler 核验保留资源、恢复副本、等待就绪并注册 IPC，成功后进入 `running`。`running` 不证明 Paseo 或模型推理健康，需另行检查连接与 `agent/status`。

出现 `failed/object_missing` 表示保留对象、PVC 或身份缺失/不符，不会自动重试。不要反复 wake 或手改数据库 refs：先人工核对 Kubernetes 对象、PVC、`k8s_refs_json` 与备份；确认原资源不可恢复时，只能显式 `purge` 或走[灾难恢复 `--adopt-worker`](resident-and-paseo.md#灾难恢复db-丢失后的存量-worker-重新登记--adopt-worker)。

### purge（真删除，不可逆）

按保存的角色引用删除 Deployment、Service、PVC、专属 Secret 与容器记录（不删除共享配置/模板 Secret）：

```bash
# 前置 released；二次确认 confirm=容器ID
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers/<id>/release"
curl -s -X DELETE -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>?confirm=<id>"

# 验证零残留：
kubectl -n agents get deploy,svc,pvc | grep <id>
```

## Paseo 客户端接入与通配证书巡检

- **客户端接入**：实例地址形如 `ctr-<hex12>.<worker-base-domain>`（例如 `ctr-<hex12>.agent.example.internal`），由 Traefik 通配入口转发至 `paseo-central:6767`。在控制台环境详情「连接信息」复制地址与该 Worker 的独立密码，按页面提示选择 SSL。
- **通配证书巡检**：通配 TLS 证书（如 `agents-agent-internal-tls`，由 cert-manager 自动签发与续期）应保持 `READY=True`：

```bash
kubectl -n agents get certificate agents-agent-internal-tls
kubectl -n agents get secret agents-agent-internal-tls -o jsonpath='{.data.tls\.crt}' \
  | base64 -d | openssl x509 -noout -dates
```

`Certificate` 非 Ready 时，按 cert-manager 事件与对应 `ClusterIssuer` 的 DNS-01 凭据排查（静态 Certificate/Issuer 对象归部署方的外部 GitOps/静态清单管理）。

## 存量 Codex 环境的用户配置清理说明

`deploy/baseline/config/codex-config.toml` 的更新只影响新建环境：已有环境在首次启动时已把旧模板复制到持久卷 `/root/.codex/config.toml`，平台不会自动覆写用户 PVC 配置或已持久化 `CatalogSnapshotJSON`。

若存量 Codex 环境希望采用新版默认行为（消除 `[features].multi_agent` 废弃告警、开启内置 `web_search` 与子 Agent、让默认模型和思考档位跟随当前激活的 `model-catalog.json`），请先备份并原地编辑 `/root/.codex/config.toml`，按需删除以下旧配置项，保留其他用户自定义配置，随后重新启动 Codex 会话。不要依赖删除文件并重启来获取最新默认模板：环境恢复使用已接受的配置快照（`CatalogSnapshotJSON`），重新生成的文件可能仍包含旧配置并导致用户其他自定义设置丢失。

- `web_search = "disabled"`
- `[features]` 下的 `multi_agent = false`
- 顶层硬编码的 `model = ...` 与 `model_reasoning_effort = ...`（保留 `model_provider = "gateway"`、`model_catalog_json`、`[model_providers.gateway]` 及 `[projects.*]`）
