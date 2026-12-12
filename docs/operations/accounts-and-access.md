# 账号与资源归属运维

本文涵盖平台本地账号初始化与密码恢复、管理 Bearer 轮换、用户启停部分结果处置，以及多用户资源归属盘点与迁移。设计依据见 [ADR 0034](../adr/0034-local-accounts-and-resource-ownership.md)。返回[运维总入口](ops-runbook.md)。

---

## 本地账号初始化与密码恢复

浏览器统一使用本地用户名和密码登录（用户名 1–64 个 ASCII 字母/数字/点/下划线/连字符且首字符为字母或数字；密码 12–72 个 UTF-8 字节，不截断，仅保存 bcrypt 哈希）。无默认账号、无公开注册；未初始化前登录与管理 Bearer 认证均失败关闭。

### 首次初始化管理员

1. 停止 CP 并备份 SQLite 数据库及 WAL 旁文件。
2. 在挂载同一数据库的受控离线维护环境，将密码通过 stdin 传入（不要写入命令行参数、shell 历史、日志或普通文件）：
   ```bash
   /usr/local/bin/control-plane accounts-init --db "$CONTROL_PLANE_DB" --username "$INITIAL_ADMIN_USERNAME"
   ```
3. 初始化持久绑定唯一管理员稳定 ID（重复执行返回冲突，不覆盖已有账号）。启动 CP 后，原集群 Secret 中的 `api-token` Bearer 绑定该管理员稳定 ID；若此前曾将该 token 用于浏览器登录，应单独轮换该 Secret 并更新运维调用方。

### 忘记管理员密码（离线恢复）

停止 CP 并备份 DB 后，在受控维护环境通过 stdin 传入新密码：

```bash
/usr/local/bin/control-plane accounts-recover --db "$CONTROL_PLANE_DB"
```

恢复不接受用户名、不新建管理员，只替换绑定管理员密码并推进凭据撤销代次，随后重启 CP。禁止用直接改 DB 或降迁移代替密码恢复。

### 普通账号、临时密码与管理 Bearer

- 管理员通过「用户管理」或 API 操作普通账号：创建用户调用 `POST /v1/users` 提交 `{"username":"..."}`；重置密码调用 `POST /v1/users/{userID}/password` 通过路径指定稳定用户 ID 并提交必填空 JSON 对象 `{}`（不传额外字段）。两者均由服务端生成一次性随机临时密码（`Cache-Control: no-store`，关闭弹窗后不可读回）。持临时密码登录后强制进入个人账号页改密，改密前仅允许查会话、改密与注销。
- 管理 Bearer 与登录密码独立，改密/重置/恢复不轮换 Bearer；轮换只需更新集群 Secret 并按部署方式让 CP 重新加载。
- 浏览器会话保存在 CP 进程内存中（8 小时 `HttpOnly`/`SameSite=Strict`），CP 重启、改密、重置、恢复或禁用账号均令旧会话失效。登录按 TCP 源 IP 限速每分钟 10 次。

### 账号启停的部分结果处置

`PATCH /v1/users/{id}` 返回 `{user, workers}`：
- **禁用账号**：先撤销平台会话，再逐 Worker 非阻塞尝试 `release`。检查每项的 `outcome`、`accepted`、`status`、`scale`、`restorePending` 与 `error`：`busy`/`failed` 需管理员显式处置；`accepted/released` 不等于 Pod 已归零，缩容失败沿 reconciler 收敛并人工核查。禁用不撤销第三方 OAuth/Lark 凭据。
- **重新启用**：仅自动唤醒因本次禁用标记且仍为 `released` 的项；原先已 `released`/`failed` 或被人工显式释放的项不自动启动，失败项保留 pending 提示供管理员核对后显式处理。

---

## 多用户资源迁移与独立直连密码

> 适用于存量无归属资源或从旧共享密码升级至多用户隔离的维护窗口，以及 `--adopt-worker` 灾难恢复后的归属补全。**执行前停写、停 CP、备份 DB，并确认待迁移 Worker 处于零副本。**

1. **盘点未归属资源**：
   ```bash
   control-plane resources-inventory --db "$CONTROL_PLANE_DB"
   ```
   输出仅含资源 ID、owner、Worker 状态/绑定和 ConfigMap 名（不含 Secret 值）。逐项人工确认 `containers`、`catalog_profiles`、`omp_configs`、`github_configs`、`lark_configs`、`skills`、`skill_templates`、`instructions`、`mcp_sources`、`plugin_sources` 的稳定账号归属（每人最多一份 GitHub 配置，冲突先手工处置）。
2. **核验原 Worker Catalog 并准备非密钥映射 JSON**：
   核对各 Worker 原 ConfigMap 的 `config.toml` 与 `model-catalog.json` 原字节（不从当前可变 profile 或默认值补造），写入映射文件：
   ```json
   {
     "owners": {
       "containers": {"WORKER_ID": "STABLE_ACCOUNT_ID"},
       "catalog_profiles": {"PROFILE_ID": "STABLE_ACCOUNT_ID"}
     },
     "catalogs": {
       "WORKER_ID": {
         "profileId": "PROFILE_ID_OR_EMPTY_FOR_BASELINE",
         "configTOML": "ORIGINAL_CONFIG_TOML_BYTES",
         "modelCatalogJSON": "ORIGINAL_MODEL_CATALOG_JSON_BYTES"
       }
     }
   }
   ```
3. **离线单事务迁移归属**：
   ```bash
   control-plane resources-migrate --db "$CONTROL_PLANE_DB" --mapping "$OWNERSHIP_MAPPING"
   ```
   单事务校验账号存在、无遗漏 owner、个人唯一性、跨 owner 引用与原接受字节；任一失败全部回滚，相同映射可重入。不接触集群 Secret。
4. **为旧共享密码 Worker 创建独立密码 Secret（仅存量旧布局需要）**：
   在零副本窗口，通过 stdin 直接创建不可变 `<worker-id>-paseo-password` Secret（关闭 shell tracing，不写普通文件）：
   ```bash
   export WORKER_ID NAMESPACE
   python3 - <<'PY' | kubectl -n "$NAMESPACE" create -f -
   import base64, json, os, secrets
   worker = os.environ["WORKER_ID"]
   value = secrets.token_urlsafe(32).encode()
   print(json.dumps({"apiVersion":"v1", "kind":"Secret", "type":"Opaque",
     "metadata":{"name":worker+"-paseo-password", "labels":{
       "app.kubernetes.io/managed-by":"agent-platform", "agentplatform.io/container-id":worker}},
     "immutable":True, "data":{"password":base64.b64encode(value).decode()}}))
   PY
   ```
   将 Deployment 主容器的 `PASEO_PASSWORD` 指向该 Secret 的 `password` 键，并移除已废弃的 `CONTROL_PLANE_WORKER_SECRET_NAME` 环境变量。
5. **启动并核验**：启动 CP，确认管理员「全部环境（管理）」与普通用户个人隔离正常，逐 Worker 在详情「连接信息」核对独立密码并重连。删除共享来源（GitHub/Lark/MCP）时若 Secret 清理失败，原所有者可按原 ID 重试同一 `DELETE`；孤儿对象无可靠 owner 依据时需人工核验，不通过 API 盲删。
6. **回退**：冻结普通用户入口，恢复升级前一致性 DB 与配套旧 CP；不要用 `goose down` 猜测归属或覆盖已轮换的独立密码。
