# 运维手册——容器操作与 paseo 通道日常命令

> 命令在集群节点执行（RKE2：kubeconfig = `/etc/rancher/rke2/rke2.yaml`，kubectl 在 `/var/lib/rancher/rke2/bin`）；契约真源为 `contracts/http/control-plane.yaml`，本文是运维速查不替代契约。

## 依赖与镜像漏洞

Dependabot dependency graph 和 alerts 用于发现漏洞；普通版本由维护者手动更新，`.github/dependabot.yml` 禁用普通版本更新 PR。security updates 当前暂停，待现有修复完成后由维护者手动开启；npm 安全更新按目录分组。常驻基座、Codex 和 OMP 资产使用标准 npm 清单和锁文件，供 Dependabot 识别。安全更新需检查 PR 和 CI，禁止自动合并。Pi 镜像冒烟将实际 CLI 版本与 `agents/pi/execution/package-lock.json` 比较，并执行工具调用及会话恢复；更新锁文件后无需另改冒烟版本，但行为不兼容仍须修复。无法自动修复的告警由维护者跟进。

Pi 的 musl 负向冒烟默认从 `mirror.gcr.io` 拉取固定 digest。镜像源不可用时可通过 `MUSL_IMAGE` 指定同一 digest 的可达镜像源。

CI 的 verify 阶段先判定变更输入：纯前端或 Pi 更新不安装 Go，也不执行无关 Go build/vet/race、Go 边界检查与 TS runtime 测试；Go 或未知输入继续执行 Go 与 TS runtime 检查。Web 安装、类型生成、三项漂移检查、测试和构建，与 Go/TS 检查在同一 runner 的两条路径并行执行，任一路径失败均使步骤失败；Go race 必须等待 TS runtime 的 `npm test` 构建 dist 后执行。并行会增加同时内存占用。tag/手动入口保留原有 Web 执行边界，没有路径过滤结果时不跳过 Go 检查。镜像 job 仍按实际冒烟需求安装 Go。PR 不上传 `.dockerbuild` 构建记录，保留构建日志、摘要及缓存；main 发布仍保留构建记录。不增加 Actions npm 缓存，自托管 runner 继续复用本地下载缓存。

Go race 使用 `GOMAXPROCS=2 go test -race -p 2 ./...`：最多两个包并行执行，每个测试进程的 Go 代码并行度限制为 2。自托管 WSL slot 虽可见 22 个 CPU，父级 cgroup 实际限制为 4 核 / 6 GiB，不能按可见核数同时铺开多个 race 进程。出现跨包集中超时时，先核对 runner 的实际资源额度；不通过重试、跳过 race 或放宽业务测试断言掩盖争抢。

HTTP 归属、共享资源和连接清理测试从已认证会话开始，仍通过真实 HTTP 鉴权验证权限；登录、密码和会话撤销用例仍走实际认证接口。OMP HTTP 测试复用初始化后的数据库夹具，每个用例仍使用独立的可写副本。
配置装配、任务环境准入和当前版本的存储测试复用已迁移的空库快照，每个用例仍使用独立可写副本。重启用例重新打开已有数据的库，迁移用例从各自的历史 schema 起跑。

漏洞跟踪保留 Dependabot，不再运行额外的源码或镜像漏洞扫描工作流。

Dependabot 告警不等于线上版本清单，也不覆盖镜像系统包漏洞或替代代码审计。生产 CP/网关由 infra-gitops 指定版本，worker 候选和实例可能仍固定旧版本；维护者需另行核对实际部署 digest。合并依赖更新后还须按发布流程重建、发布和部署镜像，才能修复线上环境。

## 访问控制面 API（先拿 TOKEN 与地址）

```bash
TOKEN=$(kubectl -n agents get secret control-plane-secrets -o jsonpath='{.data.api-token}' | base64 -d)
CP=$(kubectl -n agents get svc control-plane -o jsonpath='{.spec.clusterIP}')
BASE="http://${CP}:8090"   # Service 8090 → 容器 8080；单节点宿主可直连 ClusterIP（RKE2 实测）

# 冒烟：
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/healthz"
```

## 本地账号初始化、恢复与 Bearer 迁移（#386）

浏览器改用本地用户名、密码；管理 token 登录路径已移除。用户名区分大小写，限 1–64 个 ASCII 字母、数字、点、下划线或连字符，首字符须为字母或数字；密码为 12–72 个 UTF-8 字节，不截断。密码只保存 bcrypt 哈希；除创建/重置成功时一次性发放的临时密码外，不提供密码明文或哈希读回。管理 Bearer 仍引用 Secret 的 `api-token`，不要把它当作初始密码。
登录和改密的当前密码核验同样拒绝超过 72 字节的候选，不使用 bcrypt 的截断比较结果；核验失败不会修改密码或撤销现有会话。

**首次初始化和升级**

1. 停止 CP，备份 SQLite 及必要 sidecar；使用本次版本的二进制，在挂载同一数据库、具有部署管理权限的离线维护环境执行以下命令。命令会运行所有待应用迁移，不启动 HTTP、Kubernetes 或 worker runtime。
2. 将为此次初始化准备的密码从集群 Secret 或受控秘密输入源直接送入 stdin；不要放入命令参数、shell 历史、日志、仓库、普通文件或镜像。下例变量只表示路径/引用，不包含实际凭据：

   ```bash
   # 在可访问数据库的维护环境执行；stdin 接受密码及可选的末尾换行。
   /usr/local/bin/control-plane accounts-init --db "$CONTROL_PLANE_DB" --username "$INITIAL_ADMIN_USERNAME"
   ```

3. 初始化只创建一个管理员并持久绑定其稳定 ID，重复执行返回冲突，不同步已有用户名或密码。管理员改名后正常启动仍使用原账号，不创建第二个管理员。未初始化时，探针可工作，但登录及管理 Bearer 认证失败关闭；无默认账号、默认密码或公开注册。
4. 启动 CP，以用户名密码登录。「个人账号」可改名、改密；「用户管理」只管理普通用户的创建、密码重置及启停。API 和页面都不提供管理员创建、降权、禁用或账号删除。初始化前的共享 token 不再具有独立直接放行能力；初始化后同一 Secret 引用的 Bearer 绑定该管理员稳定 ID。由于旧共享 token 曾用于浏览器，升级时应单独轮换该 Secret 值并更新获准运维调用方。

**创建和重置普通账号**

- 创建只输入用户名；服务端生成每次独立的随机临时密码，重置也生成新值，不设统一默认密码。成功弹窗仅此次显示并可复制；应通过受控渠道安全转交，关闭后不可读回，遗失时重新重置。
- `POST /v1/users` 仅接收 `{"username":"..."}`，成功返回 201；`POST /v1/users/{userID}/password` 接收 `{}`，成功返回 200。二者返回 `{user, temporaryPassword}` 并设置 `Cache-Control: no-store`，不再接受管理员手输密码。
- 新建或重置后 `mustChangePassword` 为 true。登录后只允许查看会话、改密或注销；其他受保护请求返回 403。用户必须设置与临时密码不同的个人密码，成功清除此状态并撤销全部旧会话，随后重新登录；不强制改用户名。
- 迁移 28 保存待改密状态，已有账号保持原密码状态；离线初始化和恢复管理员不引入临时密码步骤。升级仍按停 CP、备份 DB、迁移和重启流程执行。

**忘记管理员密码**

停止 CP 并备份 DB，在相同受控维护环境通过 stdin 输入新密码，执行独立命令：

```bash
/usr/local/bin/control-plane accounts-recover --db "$CONTROL_PLANE_DB"
```

恢复不接收用户名，不查找或新建其他管理员，也不需要管理 Bearer。它只替换绑定管理员的密码并推进撤销事实；若不存在初始化记录则失败。恢复后重新启动 CP。不要用初始化命令代替恢复，也不要通过修改 DB 或绕过账号检查开放万能 token。

**会话、运维凭据与审计**

- cookie 为随机 opaque 值，服务端只存摘要，HttpOnly、SameSite=Strict、8 小时期限；HTTPS 加 Secure。会话仅在当前进程内，CP 重启全部失效，账号保留。现有浏览器会话随此次升级重启失效。
- 个人改密验证当前密码；改密、管理员重置、恢复及禁用使该用户全部浏览器会话失效，迟到登录不能绕过撤销，重新启用不恢复旧 cookie。改名不退出，也不改变历史审计主体。禁用先撤销平台会话，再逐 worker 尝试 release，分别报告受理、busy 和缩容失败；不是原子停止全部 worker，也不撤销第三方凭据或已在原生客户端持有的材料。
- 管理 Bearer 与密码独立；改密、重置、恢复不轮换它。轮换仅修改集群 Secret 的独立运维凭据，并通过既有部署方式让 CP 读取新值；旧 Bearer 随换值失效。每次认证检查稳定绑定账号的状态及管理员角色，独立执行 token 不变。
- cookie 写操作保留同源 Origin 保护。登录按实际 TCP 来源每分钟最多 10 次尝试，所有用户名/结果共用限额，不信任任意转发地址头。位于同一反代后的用户可能共享额度；不通过填用户名锁定其他来源账号。
- 账号操作沿用现有“变更后独立追加审计”语义。HTTP 操作者及目标记录稳定账号 ID，包含个人业务和独立管理入口；显式受理及其后台激活保留该操作者并脱离请求取消，自动 provision/reconcile 仍记 `system`。仅追加实际动作审计，不另记副作用前的通用请求审计；离线初始化/恢复以 `deployment` 标识部署操作。不记录密码或哈希。审计追加失败时账号变更可能已生效，不回滚；先核对公开账号状态或用新凭据验证，不盲目重试。
- 本功能不是多用户上线许可。资源归属、Paseo 跨用户隔离、旧共享凭据处置及禁用后的原生访问处置，须按下节完成迁移和联合验收后再开放普通用户。敏感 DB 备份应限制访问；降迁移会删除账号和管理员绑定，不是密码恢复或安全回退方法。


## 多用户资源迁移与独立直连密码（#388）

**先停写、停 CP 并备份 DB；迁移窗口内旧共享密码的 worker 保持零副本。完成映射、密码切换及原生验收前，不向普通用户开放。** 本流程不自动认领旧资源，不读取当前 profile 冒充历史接受内容，也不复制管理员凭据给其他 owner。

1. 使用本次二进制执行 `control-plane resources-inventory --db "$CONTROL_PLANE_DB"`。输出仅含资源 ID、owner、worker 状态/绑定和 ConfigMap 名，不含 Secret 值。按稳定账号 ID 明确映射 `containers`、`catalog_profiles`、`omp_configs`、`github_configs`、`lark_configs`、`skills`、`skill_templates`、`instructions`、`mcp_sources`、`plugin_sources`；名称、原操作者或当前引用不能代替人工归属确认。每个用户只允许一份 gh 配置；冲突须先明确处置，不能覆盖合并身份。
2. 逐 worker 核对原 ConfigMap 的 `config.toml` 与 `model-catalog.json`，包括无 profile 的历史基线；与实际已接受内容不符或证据缺失时停止该迁移，不从当前库/defaults 生成。准备非密钥 JSON 映射文件（以下是结构，ID/内容均须替换为核验值）：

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

3. `control-plane resources-migrate --db "$CONTROL_PLANE_DB" --mapping "$OWNERSHIP_MAPPING"` 在单事务中检查稳定账号、全部未解析 owner、个人唯一性、跨 owner 引用和接受字节。失败全部回滚；相同映射可重复，不转移已归属资源，也不改已有接受字节。保留 worker ID、组合、gh/Lark/OMP 绑定、PVC、server-id/身份及 Secret 引用；迁移 SQL 不接触集群 Secret。缺失证据不能靠默认管理员完成。归属迁移保留 Lark 应用身份不可变约束；appId/平台不能原地更改，换应用须新建配置。
4. 在已停 CP、worker 零副本的维护窗口，为每个旧 worker **新建** `<worker-id>-paseo-password` Secret；不要使用 `apply` 覆盖已有密码，也不要复制旧共享密码。下例只将新值由进程 stdout 直接送 Kubernetes stdin，不写普通文件、参数或日志；关闭 shell tracing，禁止命令录屏。`WORKER_ID`/`NAMESPACE` 是非密钥标识：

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

   现存 Secret 必须核对 managed/container-id 标签及格式后复用，不读回或打印密码进行比对。对既有 Deployment 的主容器将 `PASEO_PASSWORD` 改为该 Secret 的 `password` 引用（先按现网对象确认主容器名）；保持 namespace、Deployment/Service/PVC、identity 挂载及 server-id。不要借迁移改镜像或重置原生数据。缺失专属 Secret/残留共享引用会阻止 provision、reconcile、restart/wake，不会自动再生或回退。切换引用前已运行的进程仍持有旧值，所以必须零副本后再重建；旧共享 Secret 待全部消费方核查后另行处置，不能盲删。
   `CONTROL_PLANE_WORKER_SECRET_NAME` 已移除，不再读取共享密码配置；升级时清理部署中对应的 env 引用。
5. 启动配套 CP/UI，管理员在「全部环境管理」核对 owner；跨用户维护的配置候选必须来自目标 owner。各用户用自己的唯一 gh 创建/查看环境；普通请求猜测他人 ID、日志、源条目、写入和原生操作都应拒绝。个人名称允许重复，owner 在分页前过滤。网关管理、运行时写、执行准入仍拒绝普通用户；个人模型查询仅返回当前协议生效绑定。
6. 逐 worker 通过详情「连接信息」按需读取新密码并重新建立直连；响应 `no-store`，关闭弹窗清除本地组件状态，不进入全局 query cache。核对不同 worker 密码不同，release/wake、显式更新及 Pod 替换后保持；原生身份/server-id/PVC 配对连续。访问密码切换可能要求原生客户端更新已保存的密码，不等于撤销外部 GitHub/Lark 授权。

GitHub/Lark 配置与 MCP 来源删除先撤销可装配的 DB 来源，再清理 Secret。Secret 清理失败时，
原所有者可按原 ID 重试同一 DELETE；迁移 31 只保留来源类型、ID、owner 的授权记录，不保留凭据或内容，
不重新暴露已删来源，也不自动重试。删除 ID 不复用，避免迟到清理作用于新来源。
没有可信 owner 记录的历史孤儿仍需人工核验，不能仅凭 ID 通过 API 删除。

**账号启停的部分结果**：`PATCH /v1/users/{id}` 返回 `{user, workers}`。账号禁用成功后，逐项查看 `outcome`、`accepted`、`status`、`scale`、`restorePending`、`error`：busy/failed 需显式处理；accepted/released 不等于 Pod 已停止，缩容失败沿既有 reconciler 收敛并人工核查。重复禁用保留先前实际释放选择。重新启用只唤醒标记且仍 released 的项；原先 released/failed、未受理 busy 或人工明确释放项不自动恢复。重复启用不自动重试失败项，详情保留 pending 提示，管理员核对后显式 wake/release；旧 cookie 始终无效。无新恢复后台/队列。

**回退**：继续冻结普通用户访问，恢复升级前 DB 与配套旧 CP/UI；不要用 migration Down 猜测 owner 或覆盖密码。已轮换的专属密码、原生连接及集群引用须在维护窗口独立核对；恢复数据库不恢复旧共享凭据，也不承诺授权无损回退。局部 fixture 通过不能替代上述集群/原生联合证据。

## 常驻完整候选、固定实例组合与维护切换（#303 / #304）

常驻环境以 `resident-worker` 为公共基座，以 `/usr/local/bin/resident-start` 启动。Codex init 将 `codex-assets` 导出到 `emptyDir`。新 OMP 模板使用 Kubernetes `image` 卷，把固定 `omp-assets` 镜像中的 `opt/agent-assets/omp` 只读挂载到 `/opt/agents/omp`。程序卷随 Pod 重建，不进入 PVC 备份、保留或删除清单。

资产 init 与主容器顺序复用同一 CPU/内存预算；reconcile 同样校正 init 的 requests/limits 漂移。

实例的 `resident.combination` 保存基座与所选资产的确定引用。创建受理事务一次固定完整候选；同一请求重放、CP 中断后的重试与 reconcile 沿用该目标。重启、故障恢复和 release/wake 不解析共享最新引用。候选登记、`framework_images` 修改及 CP 升级不升级旧实例。

启用新模板前，确认目标节点支持可执行的只读镜像卷及其 `subPath`，当前部署使用 RKE2/Kubernetes 1.36。用独立 Worker 验证热缓存、冷节点镜像拉取，以及 Paseo 中的 OMP 启动和 reload。已有复制布局在 OMP 镜像引用不变时继续沿用。若需回退至只识别复制布局的旧版 CP，先在维护窗口停掉自动对拍，将已切换的 Deployment 恢复为其当前固定 OMP 镜像对应的 `omp-assets` init 与 `emptyDir` 挂载，再启动旧版 CP。保留原 PVC、Secret 和固定镜像引用。

### 常驻镜像 CI 与发布证明

- PR 分开判定镜像重建和组合冒烟，离线夹具或冒烟脚本改动也能触发组合检查。组合覆盖资产布局、原生插件核心场景和同卷恢复、Codex/OMP bridge 与 Agent Run。Paseo 身份验证仅由身份风险输入触发，例如身份实现、原生启动链、Codex 资产和相关夹具。未变镜像从 PR 在 `main` 上的完整 base SHA 所对应的成功 push CI 获取，按 digest 拉取。查不到成功记录或某镜像的 digest 时从当前 checkout 构建，已解析 digest 拉取失败即报错。
- main 的发布核心检查还包括离线原生协议和连接器。涉及原生插件安装、更新、配置或对应镜像和夹具的风险改动时，PR 和 main 还执行深度插件回归。路径规则见 [CI](../../.github/workflows/ci.yml)。
- 仅修改 OMP runner 或 bridge 探针时，PR 保留镜像组合冒烟，不触发全仓 Go race 和插件市场矩阵。GitHub/Lark 连接器探针改动还会在 PR 上跑实际连接器（本地用 `--pr-smoke connectors`）。混合改动按所有受影响路径选择检查。
- PR 仅在基座镜像身份、目标平台与夹具构建上下文一致时复用已加载的本地协议夹具镜像；它不缓存测试结果、身份或状态卷。main/tag 实跑时独立构建夹具，不读取 PR 的缓存标签。深度矩阵在禁用更新后验证插件不执行，在替换容器中验证重新启用的插件实际执行和工具调用。
- main 记录提交、运行平台、三张镜像的 digest、冒烟输入指纹、验证范围和能力版本。可复用直接前驱的成功 main push 证明，前提是组合 digest、平台、冒烟输入一致，且证明范围覆盖本次所需检查。复用时为当前提交记录证明，输入变化或证据范围不足时运行本次所需的冒烟。
- 若直接前驱没有成功证明，main 即使只改文档也必须跑深度矩阵，避免继承前驱已推送但未通过验收的镜像。main/tag 都先查 registry manifest；命中证明不下载镜像层，需要实跑才按已解析的 digest 拉取。
- baseline tag 只接受同一提交的成功 main push 证明，并比对实际发布组合 digest、运行平台和当前冒烟输入。缺失、过期或旧版证据触发包含深度插件回归的完整离线检查。证明损坏或同一提交的镜像组合、平台不匹配时停止发布。

本地使用 `python3 workers/resident/test/image-smoke.py BASE CODEX OMP` 运行发布核心检查。加 `--plugin-matrix` 覆盖深度插件回归，或加 `--identity` 覆盖身份夹具。

### 发布完成后原子登记完整候选

管理员从成功的 tag 发布 CI 下载 `resident-candidate.json`，原样导入，不拼接不同发布或手填能力。登记时校验组合结构和同批 tag，不在线查询 GitHub；发布来源由导入者核对。

发布 CI 根据实际拉取的 release 镜像核验组合证据。只有证明核验或回归通过才生成候选，详见[常驻镜像 CI 与发布证明](#常驻镜像-ci-与发布证明)。

```bash
curl -fsS -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  --data-binary @"$MAINT_DIR/resident-candidate.json" "$BASE/v1/resident-candidate"
curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/v1/resident-candidate"
```

控制台「运行资产 → 登记候选」导入同一文件。登记不滚动实例；创建和显式更新只从完整候选提取所选 Agent 的资产。Kubernetes 继续用现有 GHCR 凭据拉镜像。


### 新建与显式整组更新

新建页默认选择 Codex+OMP，至少选择一个 Agent；选择 OMP 时必须指定已有 `ompConfigId`，选择 Codex 时必须指定 `catalogProfileId`。模型目录只展示当前 Responses 唯一生效上游对应的 profile，后端同样校验 `upstreamAlias`；上游未知、匹配不唯一或读取失败时不受理新的 Codex 创建。所有新环境还必须选择已授权的 GitHub 配置，入口位于基本配置的 Codex 模型目录下方。必填字段以 `*` 标记，其他字段不加可选后缀；管理入口与字段标题同行。只从完整且含受管 gh 的候选受理；无候选或缺少所需资产返回 `422 MODEL_UNAVAILABLE`。已接受的同请求幂等重试返回原环境，不因网关或授权依赖后来变化重新准入。

更新前停止使用该实例的工作会话并安排维护窗口。GET 详情中的 `version` 是 CAS revision，`resident` 展示保存的组合、角色 PVC 和身份引用。`202` 只证明完整目标已持久化，后台 reconcile 才替换 Pod；不承诺活动进程或会话续接。

```bash
curl -fsS -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers/$ID/runtime-update-check" > "$MAINT_DIR/$ID-check.json"
# 审阅 status、maintenanceRequired 和 target；更新只保留实例原有 Agent。
# OP_KEY 每次独立操作生成一次；结果未知时复用原键和原请求体，不重新取 revision/target。
jq '{revision,target}' "$MAINT_DIR/$ID-check.json" > "$MAINT_DIR/$ID-update.json"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -H "Idempotency-Key: $OP_KEY" --data-binary @"$MAINT_DIR/$ID-update.json" \
  "$BASE/v1/containers/$ID/runtime-update"
```

running 按固定新目标替换；只有受理时仍为 released 才仅更新目标/模板、不主动唤醒。检查后若环境已被唤醒，本次更新可能作用于运行中的环境，确认时均须接受连接中断风险。普通更新不采用最新装配内容、不改变绑定。控制台详情「概览 → 生命周期 → 运行版本」提供按需检查和确认入口；页面访问不会查询 GitHub。一体式布局明确停止支持更新、迁移和恢复，不再提供事实登记或维护转换入口。

请求只接受用户确认的 target、revision 和 Idempotency-Key。首次受理在同一事务内复核登记候选和实例修订；变化返回 409，重新检查后确认。响应未知时重用同键同请求，不追随更晚登记的候选。

`GET /v1/containers/$ID/runtime-update-status` 独立只读观察实际 owned Deployment/ReplicaSet/Pod、镜像、init、Ready 及同 PodUID 健康 IPC。保存目标、旧 Ready Pod、旧 IPC 或固定 runtimeVersion 都不证明完成。观测失败表示“未确认”，不是成功或运行失败；实际故障显示安全原因及是否仍有 Ready Pod，不保证 Paseo/推理健康。released 仍有旧 Pod 时如实显示“尚未观察到归零”，目标尚未经运行验证。修复沿用原目标和既有对拍边界，不自动回滚或清数据。

仅升级 Control Plane 不会为补 `POD_UID` 自动重建存量 Worker。若目标镜像已 Ready 但旧 Pod 未注入此字段，修复上线后通过平台对该 Worker 执行一次显式重启，随后回读运行版本；不要手改 Deployment。

### Central Paseo 准入和 Worker 证书

用正常创建入口创建 `resident-worker`。CP 从实例 ID 派生原域名，并按原方式生成独立密码 Secret `<containerID>-paseo-password`。稳定 `server-id` 写到原有 `<containerID>-paseo-identity` 的独立键。已存在的 Worker 在集群迁移时写入旧 Paseo home 的 `server-id`，保留原身份内容、密码 Secret 和原卷。CP 从现有实例记录和 Secret 读取准入事实。

#### 已有 immutable 身份：同名替换，不生成新身份

仅适用于旧 AP 创建的、只有 `daemon-keypair.json` 的 immutable Secret。先冻结实例的管理写入与 GitOps 自动复原，停止 CP 和 Central；保存同一静止点的 CP 数据库、Central Host 数据、Worker 原生卷及可恢复的 Secret 备份。记录原 Host、客户端实见的 serverId、Agent ID、PVC UID 和可识别的历史消息。密码 Secret 不参与替换。

在停止旧 Worker 前，从其真实 Paseo home **只读**取出公开 ID（已停机则用只读挂载原 PVC 的维护 Pod）。以 Bash 执行，显式指定 `CTX`、`NS`、`ID`、`OLD_POD` 和客户端记录的 `EXPECTED_SERVER_ID`：

```bash
set -euo pipefail
set +x
SID=$(kubectl --context "$CTX" -n "$NS" exec "$OLD_POD" -- cat /root/.paseo/server-id)
[[ $SID =~ ^srv_[A-Za-z0-9_-]{12}$ && $SID == "$EXPECTED_SERVER_ID" ]]
export CTX NS ID SID
```

不匹配、找不到文件、客户端身份不明均停止。停止旧 Worker 并确认旧 Pod 已退出、无人能再创建或修改这个 Secret 后，运行下段；不要使用 `kubectl apply`、`replace --force`，不要将 Secret 导出到普通文件。备份是同 namespace 的临时 immutable Secret，名字已占用则中止，不能覆盖。

```bash
python3 - <<'PY'
import base64, json, os, re, subprocess
ctx, ns, wid, sid = (os.environ[k] for k in ('CTX','NS','ID','SID'))
if not re.fullmatch(r'srv_[A-Za-z0-9_-]{12}', sid): raise SystemExit('invalid original server ID')
name = wid + '-paseo-identity'
backup = name + '-pre-central'
cli = ['kubectl','--context',ctx,'-n',ns]
def command(args, obj=None):
    result = subprocess.run(cli+args, input=json.dumps(obj).encode() if obj else None,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if result.returncode: raise SystemExit('kubectl failed: '+args[0]+'; keep all writers stopped')
    return result.stdout
def get(n): return json.loads(command(['get','secret',n,'-o','json']))
def create(obj): command(['create','-f','-','-o','name'], obj)
old = get(name); meta = old['metadata']; labels = meta.get('labels', {})
if (old.get('immutable') is not True or old.get('type') != 'Opaque' or
    set(old['data']) != {'daemon-keypair.json'} or not old['data']['daemon-keypair.json'] or
    labels.get('app.kubernetes.io/managed-by') != 'agent-platform' or
    labels.get('agentplatform.io/container-id') != wid or meta.get('ownerReferences') or meta.get('finalizers')):
    raise SystemExit('not the expected standalone identity; no write')
original = {k: old[k] for k in ('apiVersion','kind','type','immutable','data')}
original['metadata'] = {k: meta[k] for k in ('name','namespace','labels','annotations') if k in meta}
encoded = base64.b64encode(json.dumps(original).encode()).decode()
create({'apiVersion':'v1','kind':'Secret','type':'Opaque','immutable':True,
        'metadata':{'name':backup,'namespace':ns},'data':{'original':encoded}})
if get(backup)['data']['original'] != encoded or get(name)['metadata']['resourceVersion'] != meta['resourceVersion']:
    raise SystemExit('backup or source changed; no deletion')
updated = dict(original, data=dict(original['data'], **{'server-id':base64.b64encode(sid.encode()).decode()}))
command(['delete','secret',name,'--wait=true'])
create(updated)
check = get(name)
if check.get('immutable') is not True or check['data'] != updated['data'] or check['metadata']['labels'] != labels:
    raise SystemExit('replacement not confirmed; keep writers stopped')
print('original keypair and server ID verified; no password or PVC changes')
PY
```

若删除后创建失败，保持所有写者停止。确认原名确实 NotFound 后，从备份恢复原对象：`kubectl --context "$CTX" -n "$NS" get secret "$ID-paseo-identity-pre-central" -o jsonpath='{.data.original}' | base64 -d | kubectl --context "$CTX" -n "$NS" create -f - -o name`。已有未知同名对象时停止，不覆盖。恢复原对象后可回原配套版本。正常回切无需删除新增的公开键：旧 CP 校验和挂载的是原 keypair。备份 Secret 在已确认迁移及回滚备份可恢复后显式销毁，不留作普通凭据副本。

放行需要原客户端连接原 Host、回读同一 serverId/旧 Agent 和历史，在新形态新增一次可识别的会话写入，然后停新写者、以匹配的旧版本在隔离恢复副本验证新旧历史均可读。只保留 keypair 不会搬运 Central 的 Host 记录；不能恢复新增历史时不要把切回旧镜像称为无损回滚。

原通配入口将原 Host 转给 Central。Central 使用私有 mTLS 调用 [CP 准入接口](../../contracts/http/paseo-admission.yaml)。CP 验证密码和归属，再核对已发布目标、实际 Ready Pod 和 WorkerOps UID。正常 AP 更新使用现有 `resident-worker` 发布组合。旧实例进入新形态的数据和运行资源交接在集群维护窗口执行。

| Secret | 使用方与材料 |
| --- | --- |
| `paseo-cp-admission` | CP 私有监听 `8091`。`tls.crt`/`tls.key` 对应该 Service DNS，`ca.crt` 信任 Central 准入客户端 |
| `paseo-central-admission` | Central 准入客户端。`tls.crt`/`tls.key` 使用 `clientAuth` 和唯一 URI `spiffe://agent-platform/paseo-admission/central`，`ca.crt` 验证 CP |
| `paseo-worker-ca` | CP 持有独立 Worker 签发根 `tls.crt` 和签发私钥 `tls.key` |
| `paseo-worker-probe` | CP 持有独立 mTLS 探测叶子 `tls.crt`、私钥 `tls.key` 和 Worker 信任的客户端根 `ca.crt` |
| `paseo-central-bridge` | Central 在 `/etc/paseo-central/bridge` 使用 `worker-ca.pem`、`client.pem` 和 `client.key` |
| `<containerID>-bridge-tls` | CP 按 Pod UID 签发并由 kubelet 投射 `worker.pem`、`worker.key` 和 `client-ca.pem`。新签发的 `worker.pem` 追加 Worker CA 公钥证书 |

声明 Worker 终端或 Skills 能力的固定组合要求启用 `CONTROL_PLANE_PASEO_EXPOSURE_ENABLED`。关闭时不能创建、唤醒或更新到该组合。

Central 和 CP 原生探测叶子都使用 `clientAuth` 和 URI `spiffe://agent-platform/worker-bridge/central`，分别持有私钥。Worker 在私网监听 `4601`，WorkerOps 仍使用 `4600`。CP 通过 Service 探测并重验当前 Pod 后发布目标。CP 读回这个目标并核对 UID 后通过准入 API 发给 Central。

自定义 Run 使用同一私网 Service。CP 在内存用已有 `paseo-worker-ca` 签发最长一小时的 `run-control-plane` 叶子，复用现有 Secret RBAC 和 CP 到 Worker `4601` 的网络通路。Worker 信任 `worker.pem` 链中已核验的公开根。切换组合时先部署支持该链的 CP，再用正常组合升级更换 OMP Worker Pod，确认新 Pod 已签发包含公开根的链。单叶 Pod 仍可接原生连接。回切到只接受单叶的 CP 前，结束在途 Run，并按维护窗口用回切版本重签 Worker 叶子及核验原生连通。候选环境验收见 [#475 复跑步骤](../acceptance/agent-run-475.md)。

Release 撤下目标，持久化原 Pod 的排空意图，再请求 Worker 撤销待审批调用并停止活动 Run。若拿不到回执，缩容后必须查证旧 Pod 已退出。已绑定且缺少结果的 Run 记为 `unknown/release`，可证明未派发的记为 `cancelled`。Wake 等待排空收敛，恢复算力后核验并发布新 Pod UID。每次新连接需要 CP 准入。密码、账号或归属变更可能要到客户端重连时才对已有连接生效。

#### 无人值守 Run 与 Markdown 原件

1. 部署兼容旧记录的 CP 和常驻 Worker。更新该 Worker 的 OMP 资产，确认私网能力 HEAD 返回 `X-AP-Save-Report: 1`，再发布 `tools: ["save_report"]` 和 `toolPolicies: {save_report: "allow"}` 的定义。旧定义仍可用 `tools: []`。公开 Run 和自动触发固定为无人值守，`ask` 当场拒绝。人工首发和显式续轮的 `ask` 由 Desktop 卡片审批，截止时间为 Worker 发出的 60 秒绝对时间。
2. 规则和计划按账号通过 HTTP API 创建和启停。事件规则创建后 `source` 不可修改，换来源需创建新规则。规则回复 `secretRef`。在 Worker 命名空间创建同名 Secret，将至少 32 字节的 HMAC 密钥写入 `hmac-key`，标签为 `app.kubernetes.io/managed-by=agent-platform`、`agentplatform.io/event-rule=<ruleId>`、`agentplatform.io/owner=<账号 ID>`。轮换只更新 Secret。投递用 `X-AP-Timestamp`、`X-AP-Event-ID`、`X-AP-Signature`，签名原文为 `v1\n<ruleId>\n<unixSeconds>\n<eventId>\n` 紧接原始正文。重传使用同一业务事件 ID 和正文，可刷新签名时间。[HTTP 契约](../../contracts/http/control-plane.yaml)
3. 调度器随拥有 Run 派发权的 CP 启动，即现有 Kubernetes 和 Paseo exposure 装配可用时。以五字段 cron 和 IANA 时区计算下一 UTC 时刻。停机恢复将当前分钟之前的未处理时刻合并为 `missed_while_offline`，在线慢扫描仍处理各到期时刻。暂停期间不补单。Worker 已释放或账号已禁用时，合法触发写入 `not_dispatched` 及原因。
4. 在自定义 Agent 配置的「自动化」选择计划或事件规则。「上次触发」显示最新回执；已受理时可点「查看本次结果」，未派发时显示原因。「全部触发记录」可翻看更早的回执与对应结果。文本与原件索引保存在 CP。原件随原 OMP PVC 保留，Worker 暂离线下载返回 `503`，Worker 已删除、原卷更换或文件缺失、损坏返回 `410`。如果 Pod 在落盘与上报之间替换，原卷挂回后可从运行结果中刷新原件索引，原 Run 终态保留。需要报表的触发在终态没有登记附件时显示「未交付」。

降级前停用规则和计划，结束在途 Run，再从升级前 SQLite 备份恢复。数据库回退会丢失备份后的受理、报告索引和触发记录。保留需追溯的 OMP PVC，以便核对升级前后证据。

将 CP 和 Central 作为一对升级或回切，并为新连接预留维护窗口。使用带版本的状态快照、准入和 Purge 响应。新 Central 请求 `mode: online-v2`；不带 `mode` 或仍请求 `online` 的 Central 不能通过新 CP 准入。旧 CP 也不支持 `online-v2`，不能用混部代替配对升级。旧 Central 中已签发的授权遵循原客户端到期逻辑，调用已移除的续期路径返回 `404`。保留旧 CP 所需的 `lease.key` 至回滚窗口结束。升级后用原 Host 和密码新连，确认返回正确的 `serverId` 和当前 Pod，再验证交互可以持续超过 60 秒。

Central 与接入的 Worker 镜像同时切换到 `ap-worker-bridge.v2`。WebSocket 路径仍为 `/v1/process`。v2 Worker 拒绝只有 v1 的连接，v2 Central 在未协商到 v2 时不会发起启动。切换或回切前停止旧写进程，保持原数据卷、Host、`serverId` 和 Agent ID。验收时检查断线后的接收回执、同 Pod 写入权预约与新 Pod 接管。

在支持 `native-argv-v1` 的 Worker 上，Paseo 终端以 Worker 原生用户从已登记工作区启动，使用真实 HOME、文件系统和网络。给予该 Host 的终端写入权限等同允许以 Worker 用户运行命令。先更新 Central 再更新 Worker；旧 Central 无法启动新版 Worker 终端。旧 pin 仍使用原来的终端行为。启用 Codex 活动才会在 Worker 原生 Codex 配置中安装对应 Hooks，仍须通过 Codex 自身的信任确认。回切前可在当前版本关闭 Hooks，确认已移除。

Worker 叶子最长有效七天。剩余不足一天时，现有对拍撤下目标并通过 `Recreate` 更换 Pod 和私钥。签发根到期前更新信任材料并重启 CP，再替换受影响的 Worker。协调 Central 的 Worker CA、Worker 的客户端 CA 和客户端叶子的轮换。旧 Pod 的在途执行可能结束，无法确认结果时由 Central 保留 `unknown`。

内存收益必须按完整服务边界验收：固定镜像 digest、Worker 数量、provider 组合、输入和并发，分别在旧 standalone 与新组合测冷启动空闲、同一批会话活跃及结束后的同一稳定窗口。新组合总量计入全部 Worker **及 Central**，旧组合计入各 Worker 内的 daemon；用同一指标和采样方式比较，PSS 与 cgroup 工作集不可混算。没有这组数据不宣称节省比例。

更新键、原 revision 与 target 定位不可变已受理目标，包括历史维护/OMP 更新记录；历史选择字段留在数据库中但不再是新请求输入。重放只返回原目标，不重新解析模板或写实例 Secret。无 target 的旧调用不再受理，已发布迁移不改写。

Agent 集合在创建时确定，更新不能安装/卸载 OMP 或改变 Codex/OMP 选集。已有 OMP 的更新保持确切快照并核验实例 Secret；内容变更使用独立 OMP 应用入口。需要不同 Agent 集合时新建环境，不将新环境或新空卷称为原数据恢复。

新增角色的 PVC 在发布新 Deployment 目标之前核验/创建；创建失败保留原 Pod 目标，修复后同一操作可继续收敛。已挂载的数据卷丢失仍失败关闭，不补空卷。公开 API 支持 Codex-only、默认双 agent 与 OMP-only；配置初始化、原生资产和数据角色均按保存的选集准备，不为未选择的 Codex 创建数据卷或初始化配置。已有用户 Paseo 配置不被默认模板覆盖。

### OMP 原生模板与显式应用

控制台「Agent 配置 / OMP」直接编辑原生 `config.yml` / `models.yml`，保留原文、注释与未知字段；非法 YAML 禁止保存。新建默认启用 extended context、300000 compaction threshold 与 soft compaction；模型及能力由管理员在 YAML 中配置。角色/provider 表单、模型模板与专用 `/v1/omp-configs/{configID}/models` 发现接口已移除，不保留兼容入口。

每份 YAML 必须是完整输入流中的唯一文档；第二文档（包括空文档或非法文本）整体拒绝，拒绝前不写模板或凭据。注释与块字符串中的 `---` 仍是普通内容，不按文本切割。

模型 key/header 值只写集群 Secret。默认读取/导出脱敏；管理员显式显示、复制、编辑或含凭据导出使用鉴权且 `no-store` 的接口，不将明文放入浏览器持久存储、日志、仓库或普通 PVC。未修改的脱敏占位保存时保留原值；空字符串或删除字段显式清除。含凭据导出文件按敏感资料保管，不保存到工作区或普通卷。

固定 OMP 18.12.6 不接受存在但为空的 provider `apiKey`：清空后省略该字段，并移除对应 Secret 值；空 header、未知字段和注释仍保留。模板数据库写入与返回内容读回在同一 SQLite 事务内完成，读回失败先回滚数据库，再恢复旧 Secret；不把已提交后读回失败误作未提交。

保存模板不广播。在 OMP 条目点击「应用」，选择实例、核对绑定快照与应用状态后确认中断。受理固定配置版本，模型文件字节有变化时才写实例 Secret。只读投影的双文件到位后，通过该 Worker 的 Host 请求 Central 刷新 OMP provider/cwd 并逐项原生 reload 顶层会话。环境详情保留文件、目录与逐会话结果。目录成功与模型推理分别验证。

手动注入 Skill 模板、应用 Codex 模型目录或 OMP 配置时，HTTP 202 仅表示受理；控制台关闭提交弹窗，将本次操作移到页面顶部跟踪。站内切换页面不影响跟踪，可以继续其他操作；同一环境的这三类写入在已知后台操作结束前不可重复提交。失败、部分失败和结果未知显示为可关闭的红色通知，不自动重试。刷新或关闭控制台会清除通知，不会取消服务端操作。Codex/OMP 可回环境详情核对结果；Skill 清单只证明文件存在，reload 结果须查操作状态。

状态中的 applying/activating 仅表示最近五分钟内已受理、等待完成证据，不证明持久后台任务仍存活。仅有受理审计超过五分钟或时间无法解析时返回 unknown；不自动重放，不证明原操作已停止。CP 中断或终态审计缺失时据此诚实显示未知，若后来有完成证据仍会更新结果。
文件、枚举、目录刷新与逐会话结果分别判断。枚举失败且会话列表为空不代表“无匹配会话”；即使枚举确认没有目标会话，也不能据此忽略目录刷新失败。
清空 provider apiKey 会删除其 Secret 值并省略原生字段，不会自动改成 `auth: none`。OMP 18.12.6 对自定义模型仍要求 apiKey，除非管理员明确配置 `auth: none` 或 `oauth`；移除唯一认证后原生目录失败是配置不可用，不能把字段结构合法当作 provider 已可用。

OMP 普通状态仅将数据库及其旁文件、会话、附件和指定普通目录链接到 `omp-state`。用户自行原生登录写入 `agent.db` 的凭据是接受的例外，卷备份需访问控制；平台模型 key/header 不属于这个例外。缺失或哈希不符的实例 models Secret 失败关闭，不从后来修改的共享模板重新生成。被实例引用的模板不可删；purge 仅删实例资源，不删共享模板。

### GitHub 网页授权与 worker 供给

在「外部 CLI」新建命名配置或为已有配置点击「重新授权」，按验证码打开 GitHub 页面，等待平台核验并保存。应用为 GitHub CLI，基础 scopes 为 `repo, read:org, gist`，不是细粒度限定仓库授权；组织审批、SSO 和具体仓库访问须另验。[设计边界](../adr/0033-domain-ownership-and-controlplane.md#github-连接与授权)。

配置列表为空时，空态说明配置用于集中管理 GitHub 授权并关联到环境，从框内「新建 GitHub 配置」进入；有数据时入口保留在页头。读取失败显示错误，不作为空列表。

等待网页授权时，可通过验证码旁的复制按钮复制一次性验证码，再从认证链接打开 GitHub 新标签页完成授权。

环境 Agents 页不再提供 GitHub 卡片或切换/断开入口；概览摘要显示关联配置、账号及凭据保存状态。OMP 无应用快照时保留应用状态，不再额外显示空快照说明。
新建页的 OMP、Codex 模型目录及 GitHub 授权均在标题同行提供「管理配置」。概览与「连接信息」复制相同的 Paseo Desktop `主机:端口`，保留显式端口。按页面提示选择 SSL，HTTPS 默认端口为 443。

**授权结果**

- 新建失败或取消后配置保持待授权；已有配置取消、过期或核验失败不改原有效凭据。另一数字账号不能替换原配置，同账号更名可更新 login。
- 尝试最长等待 15 分钟，取消等待 gh 退出和临时目录清理；完成前不发布取消终态、不释放同配置授权互斥，重复取消等待同一次清理。`saving` 不可安全取消；`unconfirmed` 不表示保存成功，也不保证原凭据未变，不重放、不补偿删除。
- 未确认时回读尝试和配置，核对 Secret 的非敏感 UID/resourceVersion 和「检查账号」结果。确认旧 CP 已退出后才能显式重新授权；重启后的尝试 404 不证明未写入，不能重发旧 PUT。
- `credentialAvailable` 仅表示凭据已存，不保证有效、仓库权限或 worker 已采用。浏览器不接收 token/device_code，Secret 是唯一持久凭据真源；不得导出到日志、镜像、普通文件、PVC 或 remote URL。

**选择与使用**

- 创建时必须选择已完成授权的命名配置，多个 worker 可共享同一配置。关联创建后固定；`/v1/containers/{id}/github-config` 的 GET/PUT 入口已移除，不保留兼容转发。历史未关联环境保持未关联，需要另一账号或配置时新建环境。
- 创建响应丢失、结果未知时，控制台使用上次提交的内容和原幂等键重试；后续表单修改、Responses 上游变化或凭据状态变化不会改写该请求。后端在创建锁内先检查是否已有受理结果，仅未受理的新请求执行当前准入；重试不绕过新请求的授权与上游检查。
- Codex 新受理在同一 SQLite 事务中再次核对目录关联的已核验上游；目录在准入期间改绑或消失时拒绝，不落环境记录。已有幂等受理的重放不重复此检查。
- 在「外部 CLI」为原配置以同一数字账号重新授权，不要求原 Secret 已失效，凭据仍有效时也可主动重新授权；不允许用另一账号替换原配置，也不改变关联或 Pod 模板。概览的「凭据已保存」只证明 OAuth Secret 已存；不等于 GitHub 实时连通、仓库权限或当前进程已采用。
- worker 受管 gh/Git HTTPS 每次读取当前只读 Secret 投影，缺失、空或不可读即失败，不回退继承 token/旧登录库，不执行网页登录。只约束受管入口，不隔离 root 修改或用户显式自带凭据。
- 同账号重新授权只更新共享 Secret，不重启 Pod/Paseo、不升级程序。Pod 替换和 release/wake 保留原选择；有引用配置不能删除，单 worker purge 不删共享 Secret。丢失 DB 时不从 Secret/Pod 猜归属，带凭据 orphan 不普通 adopt。

**存量迁移与回退**

1. 冻结配置/选择写入，记录引用和运行状态；release 有引用的 running worker 并等待 Pod 停止，released 保持停止。只删除 Secret 不能抹除旧 Pod 缓存。
2. 停 CP、备份普通 DB 及固定镜像映射，不导出 Secret、不删 PVC/身份。迁移 22 保留连接 ID/账号/worker 引用并改用 `-oauth`；启动清理平台专属 `-pat` Secret，失败拒启。未重新授权者失败关闭，平台清理不撤销 GitHub 旧 PAT。
3. 核对选择与数据，在原配置以同一数字账号重新授权，再显式 wake 原先运行的 worker，逐一验证实际 gh/Git。回退也先停工/停 CP，恢复匹配旧版本的升级前 DB/镜像；Down 不恢复凭据或撤销 OAuth，没有另行授权的凭据恢复方案则保持未授权。

**验收**

最终镜像用 `CONTROL_PLANE_TEST_IMAGE=<本地镜像> go test ./deploy/platform -run TestControlPlaneImage -v` 检查非 root、固定 gh、实际 tmpfs 及 SQLite 重启；部署须允许 UID 1000 写入内存登录目录，不可改用普通盘。worker 离线组合见 `workers/resident/test/image-smoke.py`。这些不代替真实 GitHub、SSO、仓库和集群投影验收。

获准环境中分别验证并发/取消/过期、同/异账号、无秘密响应与目录清理，以及获准仓库的 gh/Git 读写、解绑、共享删除守卫、purge 和恢复。写操作限临时仓库/分支并清理，不输出 token 或完整 credential protocol；未确认写入用本地 fixture，不在真实集群故障注入。

### Lark CLI 应用接入与可选用户授权（#377）

程序固定在公共 worker 基座（Linux amd64 1.0.99，发布资产 SHA-256 `fd29f51030dde6919b6ca9173bc87852d3846f253d198022ea2d9ee63527b945`），不在 CP 执行 Lark 登录、不在运行时下载或升级。候选的 `larkVersion: "1.0.99"` 仅在对应完整镜像组合验证后登记，不能给旧基座补字段冒充交付。组合冒烟已接入 `workers/resident/test/lark-smoke.mjs` 的真实离线原生命令/目录验证；它不证明真实权限、token 到期刷新或 Pod 恢复。

**应用与显式注入**

1. 在「外部 CLI → Lark CLI」新建应用配置，输入名称、App ID、平台和 App Secret。DB 只保存公开元数据；共享 `<config-id>-app` Secret 是凭据真源。编辑可改名或更新同 appId 的 Secret，appId/平台不可原地改；Secret 留空保留原值，不回显旧值。写结果未知先回读核对，不自动重发登录或补偿删除。
2. 创建环境时 Lark 可不选，未配置不阻止 worker 启动；GitHub 的必选和固定绑定保持不变。选择 Lark 时仍要求配置的共享 Secret 可用，候选声明 `larkVersion: "1.0.99"`。创建幂等身份包含初始选择，同 key 改选仍冲突；创建后的变更使用专属注入入口。
3. 在「外部 CLI → Lark CLI」点击目标配置条目的「注入」，在弹窗选择运行中环境并确认注入；更换应用从新配置条目进入，当前环境仍选择该配置时可移除。「用户授权」是独立条目操作，无引用时禁用，授权环境下拉框仅列出引用当前配置的环境；登录和本地退出在授权弹窗完成。环境详情只展示应用和用户摘要，不设独立操作卡片。复用 `PUT /v1/containers/{id}/lark`，请求 `{"configId":"<config-id>"}`，空字符串移除；没有卡片专属 API。仅采用固定交付布局的运行中 worker 接受操作；平台用户登录等待时先完成或取消。操作不重建 Pod、不重启 Paseo/agent，不修改其他 worker。
4. worker 创建时准备固定 `<worker-id>-lark` Secret，整目录只读挂载 `/etc/platform-lark`，`0400`、非 subPath。共享密钥轮换按当前选择重新交付，仅更新仍引用该配置的 worker；响应按 worker 报告失败或未确认。解绑清空交付，不删除 Secret 充当清空证明。受管 CLI 解析一个投影代际并打开密钥 FD，原生配置只引用 `/proc/self/fd/3`，应用密钥不落 PVC。
5. 注入弹窗从 `GET /v1/containers/{id}/lark` 回读 `selection`、投影交付和原生采用；环境摘要复用同一状态接口。Secret API 写成功不代表 kubelet 已投射；原生 auth status 匹配也不证明业务权限、新密钥授权或 token 刷新。投射未到位可稍后回读，或对同一选择重试注入；既有恢复/对拍路径按最后接受选择重新交付，失败不偷偷回 A。解绑以目标入口读回空选择生效，仅保证之后的新受管调用；在途命令和提供方撤权另行处理。仍有 worker 引用时拒绝删除共享配置；purge 清理 worker 副本，不删除共享凭据。
6. 旧实例不自动迁移，也不建设升级页面。资源记录的 `larkDeliveryVersion: "1"` 区分固定交付布局与相同 CLI 版本的旧布局；维护者应在获准维护窗口验证新完整镜像组合并显式整组更新，不能只补版本字段冒充实际布局。新 CP 对旧 Lark 布局的对拍明确要求维护，不隐式滚动健康 Pod；部署前需安排旧实例处理。

**身份、授权与退出**

- 原生配置明确 `defaultAs: bot`；bot 不依赖用户登录，业务上代表用户操作必须显式 `--as user`。bot 权限不足由 CLI 报错，不切身份、不登录。平台不执行业务 API 探测或 `--verify`，也不把 bot/user 验证按钮作为授权前提。
- 「用户授权」只在选定 worker 启动原生 `auth login --json --scope ...`；输入明确的空格/逗号分隔 scopes，不用裸 login、`--recommend` 或全部业务域。平台只返回公开授权链接、用户验证码和筛选结果，不转发 device_code/token，也不自建刷新器。原生状态与 token 续期/写回由 CLI 负责，平台不覆盖其更新。用户授权后默认仍是 bot。
- 进行中尝试按 caller UUID 回读，同 ID/输入不重启登录；页面刷新或 runtime 更换后的 unknown 不证明没有写盘。等待授权不长期占用公共 native writer；同一 Lark 登录未结束时拒绝另一登录/退出。取消杀掉并等待原生进程关闭，然后回读；取消/到期且无明确完成回执时保留 `interrupted-write-unconfirmed`，不 logout、不自动重放。缺失部分 scopes 可能已经写盘且 CLI 非零退出，按 `partial` 与真实原生状态呈现。
- 状态只读取该 worker 的原生用户和 scopes；下一次 user 调用由 CLI 自行刷新。「本地退出」先只读核对原生 currentApp、profile 名称与 appId，再显式指定该 profile 执行并回读；配置漂移时拒绝退出，不以 token、appSecret 或联网验证有效作为本地清理前提。本地退出不保证所有服务端授权撤销；需要全部撤销时用户在飞书授权管理页另行处理。

**专用目录、敏感备份与恢复**

- 受管 CLI 每次调用设置 `LARKSUITE_CLI_CONFIG_DIR=/var/lib/worker-content/lark/<config-id>/config`、`LARKSUITE_CLI_DATA_DIR=/var/lib/worker-content/lark/<config-id>/data`，不依赖长驻进程启动环境中的应用选择。目录 `0700`，原生认证文件由 CLI 按 `0600` 生成；已有状态不覆盖。配置改名不换目录，A→B→A 恢复本 worker 原 A 的状态；不搬用其他 worker 的用户状态。移除仅解除供给，不删除旧原生授权材料。
- 原生 config/data 的 master.key、加密条目、DPoP signer/software-file signer 等整体按凭据保护。含该目录的 worker-content 备份也属于敏感备份，须加密、限制访问并与普通配置导出分离；不得复制到普通备份、日志、工单或代码库。应用 appSecret 不放进这些目录，仍只恢复原共享集群 Secret。
- CP/worker 重启及 release/wake 使用原角色卷、最后接受的应用选择及当前共享 Secret 重新构建交付；完整专用认证材料及权限仍须保留。不要只复制 config.json/user token、重生成 master.key 或 signer，不持久化整个 HOME。材料丢失明确报告认证连续性丢失。带 Lark 投影而丢失 CP DB 的孤儿不猜应用归属，须恢复原 DB。凭据例外只适用于 Lark 专用原生材料，不扩给模型 key、其他 CLI/MCP 或应用 appSecret。

**现场验收与限制**

本地回归覆盖可选创建、应用准入、选择接受后交付失败、重建协调器后重新交付、共享轮换仅影响当前引用者、解绑清空、不变 Pod 模板及共享 Secret 删除守卫；runtime 用例覆盖交付修订、原生状态、登录等待和取消边界。Linux 隔离离线原生 CLI 冒烟验证固定程序、FD 文件引用、动态 A→B→A、默认 bot 与未登录 user 的独立状态。这些不是部署或真实授权证明。

获准测试环境仍须分别取得：不选 Lark 的实际 worker 启动；热注入全程 Pod UID、重启计数及既有 agent 进程不变；两个 worker 的应用切换和共享密钥轮换；用户显式 scopes 授权、部分权限、过期/CLI 自动刷新与本地退出；短期 token 自然到期后的真实调用；Pod 替换及 release/wake 后 bot/user 恢复。缓存 token 成功不能证明新 appSecret 已采用，不能用 WSL 目录复制替代 Pod 验收。测试需获准环境与用户交互，不据本手册擅自轮换或重启生产实例。


### AP Custom：运行环境、配置条目与日报

新建 Worker 时，先选 OMP，再勾选 Custom；创建后此选择不可更改。到「Agents」查看实际能力。等待 Worker 确认不表示已装配。版本不兼容时，按常驻镜像组合更新流程处理，重新分配助手不会更新镜像。

「配置与接入 → 自定义 Agent」列出官方预设和本账号的个人配置。添加到 Worker 仅改变对应 Host 的可选条目，不启动任务或重装资源。在官方 Desktop 选择该 Host → AP Custom；已开窗口仍显示旧菜单时刷新 Providers → AP Custom。个人配置在派发时绑定已发布的模型、思考强度和系统指令；保留“模型默认”则沿用 SDK 默认行为。显式选择需要兼容的运行器和模型，不支持的强度不会静默降级。官方新版由账号显式采用。移除条目阻止新轮，不删除已绑定的 Run 和历史。

专属 Skill、工具和 MCP 来自仓库，不使用「环境装配 → Skill／MCP」。专属 MCP 为可选的 HTTP `lookup`；管理员按 [Worker 运行协议](../../contracts/agent-run/v1/protocol.md) 为指定 Worker 配置独立的集群 Secret。未提供连接配置时只影响这个命令；界面上“已配置”不证明远端已经接受调用。使用最小权限凭据，不把原件或凭据复制到配置描述和系统指令里。

在配置详情的「自动化」选已分配的 Worker、任务指令和 IANA 时区。暂停不取消已受理 Run。没有 Run ID 时查看未派发原因；结果未知时查原 Run，不重发可能已产生外部效果的任务。文本和原件索引由 CP 保存，下载仍需能访问原 Worker 卷。要求 Markdown 的计划若只生成文本，会标为未交付原件。

在「常驻环境 → Worker 详情 → 运行」可查看该 Worker 的手动会话、续轮、API 和自动化 Run。输入 Desktop 中的 Run ID 可查看该 Worker 对应轮次的文本、状态和附件。下载已登记的 Markdown 仍要求原件可读。

在「自定义 Agent」删除个人配置前，可查看当前引用它的 Worker、自动化和活动 Run。删除配置后，运行结果仍可从原 Worker 的「运行」页签打开。Worker 删除后，账号仍可用 `GET /v1/agent-runs` 查询历史。

### Skill 控制台入口

控制台「环境装配 → Skill」分别管理模板和 skill 内容。skill 列表为空时，从框内「导入 skill」进入。有数据时导入操作保留在页头；搜索无匹配时可在空态框内清空搜索。

从模板条目点击「注入」，选择运行环境和「仅写入」或「写入并刷新空闲会话」，再预览并确认本批可能替换的同名目录。更改方式需重新预览。不同名目录保留，同名目录整体替换。状态接口返回当前操作摘要，控制台按受理 ID 匹配，并分别展示 `items` 的目录交付、`reloadStatus` 的刷新汇总和原生采用状态。首次装配沿用创建时的预览。

Agents 页的「已有 Skill」经 `/v1/containers/{id}/skills/inventory` 读取 worker 实际共享目录中含 `SKILL.md` 的直接子目录名称，包含手动安装和目录链接，不从平台责任记录推断；环境未运行或读取失败不冒充空列表。

### 命名用户指令与显式应用（#336）

控制台「环境装配 → 用户指令」提供统一配置列表，支持按名称或 ID 搜索，每项带 Codex/OMP 文字标签和独立显示名；从列表新建或编辑，原生文件名始终为 `AGENTS.md`。`/v1/instructions` 保存当前 UTF-8 文本（最多 64 KiB）及 revision；编辑不保留可选历史版本，不做继承、变量或拼接，也不放进 SkillHub。保存、删除都不下发；Pod 修改不回传。

创建高级设置可为每个已安装 agent 选择一份首次配置，未选择不注入。先确认 `/v1/instructions/{id}/preview` 的确定内容，再提交 `instructions: [{configId, confirmation}]`。创建事务校验配置未变化，固定完整内容和初始化身份；后续配置编辑/删除不改变已接受内容。

已有运行环境在 Agents 页选择配置和应用方式，再点击「预览覆盖」或指定 Agent 的「预览清除」。`/v1/containers/{id}/instructions/preview` 确认目标、内容、环境 revision、原生布局及刷新选择。提交携带同一确认摘要，受理事务校验生成摘要时捕获的环境 revision。方式、内容或相关前提变化后须重新预览。覆盖会完整替换本地修改。空文本创建空文件，清除只移除指定的用户文件。override、项目指令、其他用户来源、Skills 和历史上下文均保留。

Codex 原生目标 `/root/.codex/AGENTS.md` 留在既有 `codex-home` PVC，非空 `AGENTS.override.md` 优先，平台保留并提示遮蔽。OMP 目标 `/root/.omp/agent/AGENTS.md` 链接到 `omp-state` 的 `/var/lib/omp-state/instructions/AGENTS.md`，只持久化这个必要目录。OMP 非空 native 用户文件优先于其他用户来源；空文件、禁用 native/context-file、profile、项目设置等会改变发现行为。不静默删除或改写其他来源来制造采用；非默认用户目录/profile 的运维进程明确拒绝。锁版依据：[Codex 0.153.4 用户选择器](https://github.com/openai/codex/blob/rust-v0.153.4/codex-rs/codex-home/src/instructions/mod.rs)、[OMP 18.12.6 context files](https://github.com/can1357/oh-my-pi/blob/v18.12.6/docs/context-files.md)。项目指令仍按各自原生发现/优先级参与。

「仅写入」只操作文件。新会话按 Codex 或 OMP 的原生规则读取。选择「写入并刷新空闲会话」时，Paseo 分页查找目标 Agent 的未归档顶层会话，排除 internal、background 和子会话，并逐项复查。忙碌或待审批任务可以继续处理。零 turn 缺持久历史的刷新失败如实保留。`file` 描述用户文件交付，`reloadStatus` 描述刷新汇总，`completed` 可对应零个匹配会话。原生是否采用仍需核实。文件交付已确认时显示固定条目名，确认清除后省略。库中改名或删除不回写条目名。状态接口只返回摘要和证据，预览才返回配置正文。

首次装配与资源供给重试独立。派发前写入 dispatched，完成后在各自持久目录保存绑定初始化身份/摘要的 `.platform-instructions-initial.json`。CP 重启只核对回执补记；派发但未确认、缺回执或断线为 unknown，不自动重放。TS 注册级单写者跨 IPC 连接保护文件、回执及 Reload，旧 handler 真正结束前拒绝新修改，不排队。环境资源可用与装配状态分别显示。普通重启/恢复、Pod 替换及 release/wake 保留卷内文件和本地修改，不读取平台最新内容重铺。

旧基座缺受限指令方法或 OMP 链接布局时拒绝应用，沿既有显式整组更新升级，不因指令应用自动替换 Pod。更新前确认未持久化可写层可能丢失；不自动搬迁原 rootfs 内用户指令，不搬 Codex 卷，不持久化整个 HOME。缺失原卷仍失败关闭。

Skills 与用户指令的正式提交共用实例资源操作锁，受理前最多等待锁 30 秒（客户端取消或请求 deadline 更早结束等待）；preview 不占锁。拿到锁后重新读取环境、内容和管理范围，并重验原 confirmation，不因等待而刷新确认值。同实例锁持续到异步下发结束，不能仅凭 `completed` 推断锁已释放；不同实例不共用锁。周期对拍遇到忙实例延后至下一轮，不在前台操作后排队；已经开始的配置投影、Kubernetes 对拍和初始化回执恢复仍完整持锁，不拆开 writer 或跳过错误。

两类正式受理均先用 `BEGIN IMMEDIATE` 取得 SQLite 写资格，再在同一事务内重验管理范围 revision、环境 revision/运行状态和内容 snapshot，最后落库。数据库写资格沿用连接既有 `busy_timeout` 预算（当前 5 秒），也受请求取消/deadline 约束；与实例锁的 30 秒等待是两个阶段。modernc 默认 busy handler 不能及时响应取消，因此只在独占连接取得写资格期间临时关闭它，有界等待/重试尚未开始事务的 `BEGIN`，取得后恢复原设置；不改全局 DSN，不重放校验、写入或 commit。失败/取消使用独立清理 context 回滚；无法确认清理成功则丢弃物理连接，不把未结束事务放回池。

两类拒绝沿用 `409 CONFLICT` 和现有错误展示，不新增错误码或自动重试：

- `worker operation is busy; this request was not accepted`：等当前操作结束后再提交。实例锁或数据库写资格等待超限、原生 writer 忙不代表内容已变，不应据此修改/反复确认配置。
- `content, target or version changed; preview again`：原确认已失效，重新预览实际变化后确认；不自动替换 confirmation 或重放旧请求。

等待中取消/超时不会受理或派发这次请求；受理后客户端断线不撤销已接受操作。commit 报错不归类为可安全重试的“未受理”：结果可能未确认，先刷新核验。传输错误、未确认结果和 `unknown` 同样不自动重放。通用 `resource conflict` 可能来自其他业务前提，不能对所有 409 统一重试。


### MCP 来源与显式应用（#351）

控制台「MCP」维护唯一连接来源。stdio 使用 command、逐项 args、env 与可选 cwd（worker 路径）；HTTP 使用 URL 与 headers，只有 Streamable HTTP，不做旧 SSE 转换。所有 env/header 值均视为敏感值：只在来源 Secret `<source-id>-source` 和实例 Secret `<worker-id>-mcp` 持久化，普通 DB/API 只保存/返回掩码。更新时 `********` 保留已有键的值，移除键则删除；没有凭据导出接口。凭据应放 env/header，普通字段沿用已有可识别凭据拒绝政策。npx 随公共 Node 24 提供，uv/uvx 不预装；需要时用户自行在 worker 安装，依赖和缓存不新增跨 Pod 恢复保证。

完整发布经组合冒烟后，在发布清单记录 `mcpVersion: "1"`；候选登记按版本读取并核验清单。该字段表示 Secret 投影、内存原生文件布局与 OMP literal 适配已验证，不是在线探测。新环境创建请求不接受 `mcp` 字段；在环境运行后显式应用。已有 MCP 快照及其 Secret 在恢复时照常使用，不重新读取来源。未声明兼容能力的旧 worker 需先显式更新整组运行组合；MCP 应用本身不升级镜像或重启 Pod。已接受 MCP 的环境不能降到不支持的组合。

控制台 `/mcp` 可选择资源库或指定 Worker，环境详情复用同一张 MCP 卡片。目标默认单 Agent，可显式选择全部已安装的 Codex/OMP。选择本次完整来源集合及「仅写入」或「写入并刷新空闲会话」。预览列出添加、更新、停用、保留和移除，修改选择后重新预览。携带 `/v1/containers/{id}/mcp/preview` 返回的 confirmation 提交 `/v1/containers/{id}/mcp`，受理时重验来源版本、MCP revision、环境 revision、运行状态及原生布局。空来源集合清除所选 Agent 的平台 MCP。已接受快照、稳定来源 ID、其他 Agent 和非平台配置继续沿用原有规则。

环境详情「资源」页的 MCP 卡片上方用浅灰卡片展示现有原生配置，点击查看详情；下方卡片用于选择本次要应用的配置来源。

GET `/v1/containers/{id}/mcp/native` 只读回读两个已安装 Agent，可用 `agent` 筛选。逐项展示原生来源、与接受快照一致/不同/缺失和不支持的格式；所有任意原生值均遮蔽，不把现场内容作为可编辑导出，编辑仍使用资源库及显式应用。只读快照仅接受普通投影文件，遇到 FIFO 等非普通文件立即返回未知，不等待持久化写者。成功文件写者在既有内存回执记录精确管理名字；接受意图或名字前缀不能证明所有权。读取到的手工同名项拒绝覆盖；非托管项只读、不采纳、不删除。回读不 Reload、不连接探测；连接始终未知，不能以文件相同证明实际采用。

卡片只将实际回读条目展示为表格记录；确认清单为空时展示空态，回读未知则单独标记清单未确认，不伪造 MCP 行。来源分为「平台管理」与「非平台管理」；回读范围是 Agent 原生 MCP 配置文件，不等同于插件自带 MCP 的完整有效清单，不能仅凭「原生」推断条目由插件提供。

非平台管理不等于已持久化。启用平台 MCP 投影后，Codex `config.toml` 与 OMP `mcp.json` 链接到 `/run/platform-mcp` 的内存文件；直接原地编辑当前文件不会自动更新持久卷上的 `.platform-mcp-base.*`，丢失内存输出的 Pod 重建会恢复旧基础配置。平台应用前已有、或后续成功写入基础配置的非托管条目才能沿该恢复路径保留；不要仅凭配置路径位于 Agent HOME 下判断持久化完成。

接受摘要通过普通 ConfigMap 的 `mcp-digest` 下发；敏感 JSON 通过 `/etc/platform-mcp/<digest>.json` 下发，启动与显式应用同时核对摘要。每次 Secret 发布同时保留新内容和此前已接受内容，DB 提交后才选择新摘要；CP 在 Secret 写入和 DB 提交之间退出时，旧接受版本仍可读取。来源 DB 同样只记录 Secret 摘要，不记录敏感值；每个 Secret 最多保留本次与此前接受的两个版本，不累积历史。`/run/platform-mcp` 是 memory emptyDir，Codex `config.toml` 和 OMP `mcp.json` 链接到此处生成的原生配置；PVC 上 `.platform-mcp-base.toml` / `.platform-mcp-base.json` 仅保留已去除平台 MCP 名字的其他设置，供丢失内存输出后恢复。缺快照或摘要不符失败关闭，不从当前来源补造。普通重启、替换和 release/wake 仅重建已接受配置，不自动重放 Reload；purge 删除实例 Secret，不删除共享来源 Secret。备份必须包含 DB 与对应集群 Secret；失去原登记时不从 Pod/Secret 推断接受事实。

锁定 OMP 19.1.1 的 native discovery 会展开 `${...}`，并把 env/header 普通值继续按环境名或 `!command` 解释、丢弃空值。资产构建中的 `agents/omp/resident/adapt-mcp.mjs` 只为平台 `mcp-` / `public-` 名字且 `platformLiteral=true` 的条目关闭此层展开，并传递 upstream 已有的 `envPolicy=literal` / `headerPolicy=origin-locked`。CLI 使用同包 Bun source entry，与 Paseo SDK 共用适配。源码形状改变时构建拒绝。升级 OMP 时必须重新核对这条原生安全边界。

「仅写入」仍允许原生热发现。选择刷新时，只尝试所选 provider 的空闲未归档顶层会话，沿用 internal、background 和子 Agent 排除与逐会话复查。忙碌或待审批任务可以继续处理。零 turn 缺持久历史的刷新失败如实保留。结果分别展示 `delivery`、`native` 的刷新证据、`connection`、`registration` 和 `adoption`。会话数量只按实际返回的证据计算。锁定 Paseo API 将后三项报告为 `unknown`。遇到部分失败、超时、CP 重启或失联时，回读现有状态核实。系统不会自动重发操作。

验证分层：`workers/resident/test/image-smoke.py` 包含真实文件/普通卷隔离回归，不代表 MCP 连接验收。完整验收还须用锁版 Agent + 真实 MCP fixture 检查 stdio argv/env/cwd、HTTP headers、工具发现与实际只读调用，覆盖 npx、用户安装的 uvx、缺程序/依赖失败，以及 env/header 中空值、环境名样式、`${...}`、`!command` 字面值不被执行/改变。分别留存文件解析、原生加载、真实调用证据；不可用 model catalog 刷新代替。再改变/删除来源，验证目标范围及替换 Pod、release/wake 仍采用旧接受内容，并检查 DB、PVC、普通 API 和日志没有敏感值。

### 原生 Plugin/Hook（#353）

控制台 `/plugins` 将 Codex / OMP 放在同一资源库列表，Agent 是筛选和原生格式选择；同一页可选择指定 worker，环境详情复用原生清单与操作。添加公共 GitHub Git 链接只读取 Git HEAD 公告及该 commit 下固定的原生 marketplace 清单文件，单次读取上限 1 MiB、总读取预算 45 秒，不下载整仓归档、不调用 GitHub REST 认证接口。按各 Agent 原生路径与清单语义发现插件，不按同名合并或转换格式。平台库 HTTP 为 GET/POST `/v1/plugin-sources` 与 DELETE `/v1/plugin-sources/{sourceID}/plugins/{pluginName}`，删除带 revision 校验。库快照版本/commit 与 worker 实际安装版本分开展示；没有后台同步或第二份 worker 期望态。

来源仅为条目信息，不独立占行；同一仓库的多个 Plugin 分别安装、分别删除。删除仅使用 `DELETE /v1/plugin-sources/{sourceID}/plugins/{pluginName}?revision=...`，不提供整来源删除入口；删除最后一个条目时同时清理来源，已安装插件不变。没有兼容条目的导入会失败，不创建空来源，也不覆盖已有清单。既有空来源不显示占位行，重新添加其仓库可恢复发现的条目。

来源首次创建使用新的不透明 ID；重复添加同一 Agent＋规范 URL（忽略仓库大小写与 `.git` 后缀）时原子更新原来源的完整清单、恢复已删除条目并递增 revision，保留 ID，不触发 worker 操作。迁移 25 的数据库唯一索引继续保证同一 Agent＋规范 URL 只有一个来源；并发重新导入共享同一身份并依次递增版本。旧 revision 的删除确认返回冲突；最后条目删除后重新添加会创建新 ID，旧来源或条目确认不能作用于新来源。

条目“应用”只安装当前选中的库条目及其所属 Agent，目标仅可选择运行中且包含该 Agent 的 worker；不提供另一 Agent 的开关或追加插件选择。应用结果与原生回读仅针对该条目，不自动重发未知写入。POST `/v1/containers/{id}/plugins/{agent}/install` 解析已保存来源与条目，在原生写锁内按需登记 marketplace、安装并保存普通状态。同名 marketplace 指向不同来源或已有相同安装 ID 时拒绝，不覆盖。刷新库快照不更新安装，库删除不卸载，卸载不删库。`/hooks` 入口仍退役；Hook 保留为原生 Plugin 附属内容。

GET `/v1/containers/{id}/plugins/{agent}` 回读原生版本、来源和启用事实；没有可证明平台安装身份的回执，因此条目诚实标为 `origin:native`，不从资源库名称推断平台托管。公开 POST 的 `plugin-enable`、`plugin-disable`、OMP `update` 及 Codex `update-marketplace` 与 Hook 的 `enable` / `disable` 分开。插件操作使用精确安装 ID，市场更新使用精确原生市场名，Hook 操作使用 key/currentHash。Codex 插件开关经原生 `plugins[pluginId].enabled` 用户层 CAS；OMP 经原生 enable/disable CLI。OMP 显式更新先刷新对应原生市场，再 upgrade 精确 user-scope ID，保留启用状态；不依赖平台库快照。所有操作都回读原生结果后才报告成功。固定 IPC 仍为 `plugins/list`、`plugins/apply`、`plugins/review`，不暴露任意命令、路径或 RPC。

控制台的插件管理仅操作所点行的 Agent 与原生安装 ID，不提供跨 Agent 选择。OMP 可更新单个插件；Codex 0.169.0 只能更新整个市场，因此单插件管理不提供该动作。市场 API 仍使用 `plugin marketplace upgrade <name> --json`，要求一个已配置的 Git 市场名，不接受升级全部市场或本地路径市场。原生升级错误或回读未确认仍为 unknown，不自动重放；刷新平台资源库不会更新已安装插件。

Codex 使用原生 marketplace/plugin CLI 和 app-server `hooks/list`、`config/read`、`config/batchWrite`；按原生 key/currentHash 审阅并在提交时重验。`enable` / `disable` 独立修改该 Hook 的原生 `enabled`，保留 `trusted_hash`；启用要求原生 `trusted`，受管理项不可写。信任只更新精确原生 hash，撤销只删除该 Hook 的 `trusted_hash`，保留其他状态；写入继续带用户层 `expectedVersion` 与 `reloadUserConfig`。查看和取消零写入，源码读取有界且 best-effort；原生排除的 `.venv`、缓存等运行产物不纳入平台新指纹。Hook 卡片按 Agent/完整 pluginId 聚合、按 key 去重，详情按原生事件和 displayOrder 展示各 handler。OMP 仅使用原生 `getAllPluginHookPaths` 与 Hook capability 发现声明或 conventional Hook 入口；普通 extension 不算 Hook，不 import 插件推测动态事件，注册/执行保持 `unknown`，不提供逐 Hook 信任或启停开关。安装与信任弹窗保留第三方代码、worker 用户权限和新会话边界。

Hook 开关显示只取原生 `enabled`；信任、受管理和操作进行中仅限制操作权限，不改写显示事实。源码预览保留读取上限与敏感内容排除；省略依赖目录、敏感文件、超限内容或无法读取的内容时，`contentComplete=false`，不将“读取到的部分”称为完整源码，也不另造平台 hash。

普通状态：Codex registry/cache、用户配置和原生信任复用 `codex-home`；临时 MCP config 链接经既有 Secret 过滤投影保存普通基底。OMP 的 Plugin 和 marketplace 元数据复用 `omp-state`，`XDG_DATA_HOME=/run/omp-data` 仅将数据库、会话、附件、普通目录和 Plugin 逐项映射到角色卷；marketplace 原生原子写入临时副本，ACK 后保存角色卷。不整体持久化 `.omp`，不新增卷，不将模型、身份或平台 MCP Secret 写入普通基底。手工装在其他临时路径的依赖不承诺恢复；本地 Plugin 来源必须位于既有持久角色。凭据 URL、命令、flags 和嵌套 npm URL 不作为安装入口，私有 Git 沿用现有凭据边界。

原生结果回读与普通状态落盘分别确认：`completed` 表示两者成功；回读确认后保存失败为 `partial`，失联/超时或无法回读为 `unknown`。不要据此自动重放；先重新读取原生清单与信任状态。Plugin 与 MCP 共用 worker 写锁，客户端断连不会提前释放实际写者；CP 同时复用环境操作锁。新会话重新发现，现有会话不自动 Reload，不承诺即时采用。

定向隔离验证（不发布、不访问外网）：

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/plugins-http.test ./internal/adapters/httpapi
python workers/resident/test/image-smoke.py <base-image> <codex-assets-image> <omp-assets-image> --plugins-only --http-test /tmp/plugins-http.test
```

脚本创建并清理独立角色卷，以锁版原生程序、Paseo 和离线协议模型夹具验证原生来源登记与安装、已有安装拒绝覆盖、真实新会话 Hook/Skill/MCP 采用、插件停用后不采用及重新启用、OMP 禁用状态更新、Codex 所选市场两个插件更新且保留启用选择/另一市场不变/新内容不自动信任、保存失败、断连互斥、审阅/撤销/过期 hash、独立新容器恢复及卸载后 Hook/Skill/MCP 不再采用。模型夹具遵循原生发现：Codex 按 Skill roots 表展开短路径，OMP 通过 `read` 读取已公布的 `skill://plugin-skill`；不从安装清单强制读取缓存文件。采用证据断言真实工具返回内容，共享与插件 MCP 工具分别命名，避免将共享工具调用误判为插件采用。`--http-test` 额外验证实际鉴权 HTTP→已保存条目安装→TCP IPC→原生落盘、删除最后一个库条目后安装保留，以及 Hook 审阅/信任；公共 GitHub 元数据读取另验。上述新增路径未执行前不得宣称原生采用已通过；它不证明真实 LLM 推理、Kubernetes PVC 替换或私有仓库认证。

OMP 插件夹具使用锁版原生 CLI 和隔离的本地模型验证工具发现及实际采用。

Codex 普通配置持久化保留可供原生命令增量编辑的 TOML 表；新增市场或插件不得覆盖已有项，更新不得重置停用选择。

### 实例内公共资源库（#402）

公共资源位于 Skill、MCP、Plugin、用户指令各自主题页的「团队共享」，不设独立公共中心。Skill 页的「组合模板」位于最左并作为默认页，「我的 Skill」使用显式 `tab=content`。个人与共享 Skill 均进入同一详情页、复用文件树和正文，返回保留来源视图及管理上下文；不再使用共享专属内容弹窗。指令、MCP、Plugin 从原有页面提取同一组弹窗组件，私人编辑与共享只读详情共用；共享详情无保存入口。搜索栏到内容区统一 24px，作者、发布修订、时间与操作留在条目，不展示版本下拉、计数说明或固定教学提示。
Plugin 共享列表沿用私人列表的 `resource-identity` / `resource-icon` 名称列布局；作者、发布修订和日期对齐名称正文，不另设公共列表图标或字号。
管理员从「团队共享」页头发布或更新。共享 MCP、Plugin 和用户指令选好运行中的目标环境后直接确认应用或注入，不显示中间预览；后台仍校验确认，MCP 和指令按操作 ID 查询结果，不把受理当成完成。共享 MCP 可勾选一个或多个已安装的 Agent，本次输入的个人凭据用于所有勾选目标，受理后清除表单中的凭据。共享 Skill 支持查看和复制；要注入环境，先复制到私人库，再加入组合模板。
环境详情的「资源」页在宽屏上按 2:3 分列：左列为 Skill 和用户指令，右列为 MCP、Plugin 和 Hook。两列独立滚动，隐藏滚动条；窄屏或较矮窗口恢复整页单列滚动。已有 Skill 以标签自然换行，`resource` 参数仍定位到对应卡片。
宽屏下，鼠标进入两列中缝附近的透明感应区，或用键盘聚焦折叠按钮，可收起任意一列；边缘的展开按钮可恢复双列。收起和展开有短暂横向过渡，并遵循系统的减少动态效果设置。
环境详情的 Skill 和用户指令卡片只在有对应记录时显示已有内容；覆盖和重载的影响统一用灰底提示展示。
只有管理员能从自己的私人库发布或更新，并下架任一当前条目；普通成员仍可浏览、选用及复制。普通成员发布记录仅有 Draft 测试覆盖，不是生产迁移证据。已上架条目仅在公开内容改变时升版；无变化返回 `PUBLIC_RESOURCE_UNCHANGED`，共享版本与发布时间不变。下架后重新发布使用新发布 ID，不重新启用旧确认。
公共库每份资源仅列出当前可用发布。被替代或下架的发布不能新选用、复制或受理，不回退到历史版本；登录用户仍能凭确切 ID 只读查看曾公开的内容。私人库加载时检查列表中副本的公共来源，仅有可用新版时显示「更新」。明确确认后，只更新该副本，不修改 worker 已接受配置，也不会继承发布方的私人凭据；提交时服务端重新核对发布版本和私人修订。不提供历史选择或自动升级，不开放作者私人资源、worker 或凭据。

直接选用固定当前发布，不创建隐藏私人项；复制生成独立私人资源。公共发布与受理在 SQLite 既有事务重验当前性，发布替换或下架先完成则拒绝迟到的旧确认，不撤销已接受操作的完成/恢复及私人副本的编辑/应用/删除。公共 Skill 是单个完整目录（含辅助文件与权限），不发布 Skill 模板、Catalog 或 OMP 配置。公共资源统一在环境创建后选用；私人 MCP 同样只在环境创建后装配。首次私人指令按 Agent 选择，选中后直接打开确认，确认后在下拉框显示名称，选择「不注入」可清除。

公共 MCP 仅保留必须填写的 env/header 键，所有原作者值、Secret 引用和摘要均移除；选用或复制时必须完整提供个人绑定，掩码不能作为值。消费者绑定仅走个人/目标 worker 的既有 Secret，预览与持久化快照脱敏；保留已受理公共连接时按目标 Agent 复用其自己的绑定，不借用同一环境内其他 Agent 的值，也不回读作者凭据。发布者仍须核对命令、参数和 URL 中没有手填秘密。
从「我的 MCP」应用单条配置时，多 Agent 环境可分别勾选 Codex、OMP 或同时勾选两者，至少选一个才可确认。单次操作读取这条私人配置的当前修订，各 Agent 的其他已受理 MCP 保持不变。公共 MCP 选用仅替换本次指定发布系列，同样保留其余连接的已受理定义与绑定，不回读私人库新内容，私人来源已删除也不阻止保留。环境内原有批量覆盖入口不变。

Plugin 分开记录目录传输、插件本体来源、公共定义版本和原生实际安装版本。Codex 支持原生市场里的 npm 条目，不支持裸 npm 或平台生成的本地市场；OMP 支持独立 `npm:package@spec` 和公共 HTTPS JSON/Git 市场，不把 OMP 尚不支持的“市场 npm 条目”转换成其他格式。重新登记同一 OMP npm 包的 spec 更新当前私人定义，保留来源 ID；已发布定义不跟随变化。选用公共定义使用原 spec，区别于按包名执行的原生 upgrade；显式替换安装后恢复此前停用选择，不自动授予 Hook 信任。外部 npm 范围、Git 或 HTTP 内容可能变化，不宣称冻结外部制品。原生回读和普通状态保存继续分别报告 completed/partial/unknown，不自动重放未知写入。
公共 Plugin 的确认绑定目标运行修订；取得既有 worker 操作锁后，受理事务再次比较 `desired_revision`。确认后运行修订已变化则拒绝，不写公共选择、不派发原生安装，须重新确认；不新增锁或队列。
旧 worker 仍可执行已有私人 Git 市场安装。独立 npm、HTTPS JSON 市场安装及公共定义替换要求固定组合声明 `pluginInstallVersion: "2"`。该能力声明随通过[发布验证](#常驻镜像-ci-与发布证明)的组合交付。独立私人 Plugin 副本保留原生定位，但不占用私人登记的同源唯一索引；如已产生同源副本，旧索引的数据库降级会拒绝，不删除副本。

本地隔离复核：Windows，OMP 18.22.0（项目锁版的真实源码 CLI）、Codex 0.169.0（本机与项目依赖同版），临时 HOME/XDG、npm/Git 配置和信任 CA，惰性自制包及回环服务，无真实模型调用或既有凭据。已验证 OMP 独立 npm 精确重装、停用状态及按包名更新，HTTPS JSON 市场 Git 条目安装/更新；Codex npm 市场两个条目的安装与整市场 1.0.0→1.1.0 升级。OMP `--force` 重装会重新启用插件，故平台必须还原旧状态；原生 upgrade 保留停用。另以真实 OMP discovery 验证平台 private/public MCP 的空值、`${...}`、`!` 字面值与策略，非托管展开不变。项目 Codex 依赖已同步升级到 0.169.0；本机证据不替代 Linux worker/Paseo 新会话采用、角色卷恢复或 Kubernetes 验收。

补测确认 Codex `plugin add` 同样会重新启用既有停用插件。公共定义替换复用既有 `config/read` / `config/batchWrite` 用户层 CAS，安装后恢复旧停用选择，再回读原生结果；真实 0.169.0 app-server 复核确认所选插件恢复为停用、同市场另一插件仍启用。既有 Linux 原生冒烟已补充“两种 Agent 停用后显式替换、仍不采用插件”的回归场景，尚未在本次本地链路执行。





### 一体式支持终止与受支持恢复（#400）

一体式 worker 迁移支持已终止：`/facts`、维护转换及旧布局 adopt 接纳均已移除。缺少固定拆分组合的已有记录明确报告不支持/需维护，不能通过补写候选、默认镜像、空卷或新身份伪造恢复。历史 `legacyFacts` 和无消费者镜像映射保留供查阅，不自动删除或改写数据。

本次代码退役不证明仓库外调用者或集群存量已盘点，也不授权删除 worker、PVC、Secret 或用户数据。部署前由维护者安排存量处置、停写与一致性备份；不要重新启用旧写者与新 CP 同时管理同一 DB。

受支持拆分组合的 `--adopt-worker` 仍只读核验现网对象后登记：原角色 PVC、稳定身份、资源归属/完整性与 running worker 的 owned IPC Secret 均须满足。已有 OMP、MCP、Lark 等无法从现场证明接受快照/归属的装配事实仍拒绝普通 adopt，应恢复原 CP DB 备份，不从最新模板推断。

恢复使用原固定组合、原角色卷与原身份；允许重建缺失 Deployment，但原 PVC、身份 Secret 缺失或归属不符时失败，不创建空卷或新身份。旧 Lark 交付布局的独立维护保护仍保留，不属于一体式迁移。


### 失败与人工恢复边界

整组更新失败可能已保存目标或部分替换模板。保存 DB/对象/事件证据，保留原数据卷和身份；必要时停止 CP 写者阻止继续对拍。修复缺项后沿用原操作键与请求体，不用改候选或新键让同一次操作换组。新候选失败不自动回退。

不承诺任意失败都能自动回到旧程序。源码/CP 镜像回退不等于数据或运行形态恢复；如需人工回退，先在 DB 副本验证旧版本兼容性，核对升级后元数据差异、原数据与身份连续性，再由维护者决定恢复一致性备份及匹配部署。禁止把 `goose down`、重建 PVC、新身份或旧 CP 的共享镜像收敛当作恢复方案。

### Pi 临时执行镜像映射（保持原语义）

`framework_images` 只允许写入有实际执行消费者的 `pi`，供 `internal/execution/environment` 解析/检查 `RuntimeImage` 与执行准入。HTTP、离线 CLI 和控制台一致拒绝 Codex/OMP 等无消费者写入；常驻创建必须显式传入非空 Agent 集合并从完整候选取目标。历史映射只供查阅/显式管理，不自动清表或迁移数据；它们不触发常驻 rollout。

Pi 离线初始化/恢复仍可用 `control-plane --configure-worker-image=pi --image-repository="$REPOSITORY" --image-tag="$TAG" --db=/data/control-plane.db`；须先停写、备份，打开 DB 会执行全部待迁移。不同值默认拒绝，明确恢复才加 `--overwrite-worker-image`。不得按框架拼接常驻候选。

### 网关旧写入口退役（#400）

写入统一使用 `/v1/gateway/protocols/{protocol}/config` 与 `/v1/gateway/protocols/{protocol}/upstreams/{alias}/activate`；管理面使用对应 `/admin/protocols/{protocol}/*`。旧 CP PUT `/v1/gateway/config`、旧激活 POST 及管理面旧写别名均拒绝。GET `/v1/gateway/config`、GET `/admin/config`（含执行实例 ID 响应头）与上游组 CRUD 保留。

升级前先迁移仓库外脚本及其他调用者到现有协议路径，再冻结写入：先升级 CP/UI，确认调用方只使用协议化写入，再升级删除旧写别名的网关；确认两端协议写与保留 GET 后解除冻结。回退同样冻结写入，先恢复兼容旧接口的网关，再回退旧 CP/UI，避免旧调用方先遇到已删除的接口。保持 CP 单写者并按上述一致性备份约定处置数据库；不自动回落旧写入口。本次仅完成代码退役与本地验证，不代表已执行消费者盘点、升级或回退。



## 容器生命周期（ADR 0006 状态机）

### 创建（202 异步供给）

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"m","agents":["codex","omp"],"ompConfigId":"<selected-omp-config-id>"}' "$BASE/v1/containers"
# 只建 Codex 可显式使用 agents:["codex"]；其他可选项见 CreateContainerRequest。
# 就绪标志：
kubectl -n agents get pods -l worker=<containerId>
```

首次供给直接校验 Kubernetes 创建成功时返回的不可变 Paseo 密码、身份 Secret。遇到同名创建冲突才重新读取并核验；已有 Deployment、PVC 和 Secret 的归属及恢复检查保持不变。

### 列表与状态

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers" \
  | python3 -m json.tool | grep -E '"containerId"|"status"'
```

状态语义：`running` / `released`（Scale 0 停算力，对象与 PVC 全保留）/ `deleting`
（purge 执行中/失败残留的瞬态——完成后容器行删除，GET 返回 404，容器名与
幂等键释放；残留行重入 purge 幂等补完清理，ADR 0013）。

### 自动 idle 回收已退役

worker 不再按空闲或旧策略自动释放，停算力需显式 release；released⇒0 漂移修复、现有唤醒、runtime 诊断与 catalog 保留。旧策略 API/UI 与活动计数字段的删除边界见 [ADR 0017](../adr/0017-retire-automatic-idle.md)，控制台升级后刷新，旧脚本按新契约更新。

- **先 CP 后 worker**：停旧 CP 并排除其它旧写者，作 SQLite 一致性备份（SQLite backup 或停写后按 WAL 纪律处理，不能只复制活跃主文件）；先部署无 evaluator 的 CP/控制台并核对迁移，再更新 worker。仅改镜像 tag 不代表存量 pod 已更新；发布仍走 ADR 0016。
- **回退**：迁移 9 已删除策略值，Down 仅恢复全 NULL 列，不能直接用旧镜像配新 schema。停新 CP、恢复对应升级前 DB、核对升级后元数据差异，且在启动旧 CP 前明确禁用旧 idle 配置；否则备份中的旧策略会恢复自动回收。回填列方案须单独验证旧版本兼容性。
- **部署后检查**：running worker 不因旧策略变 released/Scale 0；手动 release/现有唤醒、released 副本收敛、IPC 诊断与 catalog 正常。

### Central 归档恢复与 WorkerOps 更新顺序

先部署支持 `refresh_active_agent_request`、同时让旧 `refresh_agent_request` 只刷新未归档 Worker Agent 的 Central。随后更新 resident 镜像映射，核对运行中 Pod 实际使用的新镜像，以及 released Worker 下次 Wake 使用的映射。所有 WorkerOps 都发送受保护请求后，再部署支持原版 Desktop 通过 `refresh_agent_request` 恢复归档的 Central。

回退到旧 WorkerOps 前，先恢复第一阶段 Central。旧 Central 返回 `protected-refresh-unavailable` 时，按操作结果分别检查文件交付和会话刷新。

WorkerOps 优先发送 `refresh_scoped_active_agent_request`，由 Central 在会话刷新时匹配发现阶段的 provider、cwd 和 workspaceId。只有该请求收到匹配 requestId 的 `unknown_schema` 时，WorkerOps 才重新枚举目标、逐个回读会话与投影，再发送旧版受保护的 `refresh_active_agent_request`。超时、断连或无法确认的结果按 `unknown` 处理。没有 workspaceId 或作用域变化的目标跳过，`next-start` 仍由下次启动生效。

排查配置延迟时，CP debug 日志分别记录 Kubernetes 投影请求、WorkerOps 调用、准入及 TLS 前后检查。WorkerOps stderr 分别记录投影等待、Central 连接（含 admission）、会话发现、目录模型确认、受保护刷新和旧版兼容回读的毫秒数。

### release（停算力；幂等）

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/release"
# 已 released 再调 → 202（幂等，live 实测）；对 deleting 残留行调 → 409（正确拒绝）
```

### 唤醒

```bash
curl -s -w "\nHTTP %{http_code}\n" -X POST -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>/wake"
# released→creating 202；creating 202/running 200幂等；failed/deleting409；missing404。
# 操作锁忙409 CONFLICT，未提交受理；可读取详情再重试，不制造会话。
```

202后读取容器详情：已有reconciler下一轮（默认60s）核验保留资源、恢复副本、WaitReady和IPC注册，成功进入running；失败查看failureReason。running不证明Paseo/Codex交互健康，另外检查原生通道与agent/status。

`failed/object_missing` 表示保留对象或 PVC 缺失/身份不符，为避免重建空原生数据，不在自动重试白名单。不要反复 wake 或改 refs 猜测恢复：先人工核对 Kubernetes 对象、PVC、DB `k8s_refs_json` 与备份；确认资源确实丢失后，只能显式选择 purge 放弃该 worker，或走专项数据恢复流程。

### purge（真删除，不可逆——按保存角色删除 PVC、身份与容器行）

```bash
# 前置 released；二次确认 confirm=容器ID
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/v1/containers/<id>/release"
curl -s -X DELETE -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/containers/<id>?confirm=<id>"
# 202 后行即删除：GET → 404，列表不再出现，同名可复用
# deleting 残留行重入幂等（补完清理）；行删除后重调 → 404
# 验证零残留：kubectl -n agents get deploy,svc,pvc | grep <id>
```

### 灾难恢复：DB 丢失后的存量 worker 重新登记（--adopt-worker）

DB PVC 丢失/重建后，存量 worker 的集群对象（Deployment/PVC/Service/独立密码及身份 Secret）可能仍在，
但不在新 DB。`--adopt-worker` **只校验集群对象并登记待映射事实**，不恢复 owner 或已受理 catalog，
不修改集群对象，也不启动 reconciler；退出成功不等于恢复完成。

1. 冻结普通用户入口、停止 CP 服务并备份恢复工作库。优先恢复一致 DB 备份；需要重新登记时，
   先从可信备份恢复稳定账号（含管理员绑定）和可独立恢复的来源元数据，保留原 ID。
   不能通过同名新账号冒认原身份；缺少稳定账号依据或无法核验原 catalog 时保持冻结。
2. 在具有原 Kubernetes 配置、正确 `CONTROL_PLANE_DB` 的维护环境执行（不是在仍运行的 CP 服务旁并发改库）：

   ```bash
   control-plane --adopt-worker <container-id>
   # 校验现网 owned 对象/Secret → 登记 running/released + refs(adopted)
   # 输出“待资源映射”；此时 owner/catalog 仍缺失，访问与对拍尚未恢复。
   ```

3. 执行 `control-plane resources-inventory --db "$CONTROL_PLANE_DB"`，按“多用户资源迁移与独立直连密码”一节
   准备明确 owner 映射。核验原 worker ConfigMap 的 `config.toml`、`model-catalog.json`，
   将原字节放入该 worker 的 `catalogs` 条目；`profileId` 必须与登记后的实际绑定一致（未恢复绑定时为空），
   不读取当前可变 profile，也不以 CP 默认 catalog 替代原内容。不要把 Secret 值放进映射文件。
   若涉及连接或装配绑定，须在登记后从可信备份恢复原引用；Adopt 和 owner 映射不从 Pod/Secret 推断这些关系。
4. 离线执行 `control-plane resources-migrate --db "$CONTROL_PLANE_DB" --mapping <mapping.json>`。
   只有映射完整成功后，才启动 CP，以所有者读取并核对固定内容投影；同时核对独立密码、
   identity/server-id/PVC 连续性，完成联合验收后再开放普通用户。

日常运维仍走 API + Reconciler；此流程仅用于「集群对象在、DB 登记缺失」，不增加自动恢复能力。

## paseo 手机通道

### 手机配对

地址 `ctr-<hex12>.agent.internal.lorelum.com`（= 容器 ID = kubectl 对象名，三合一零转换；
#193 内网化，经集群内网代理 → CoreDNS rewrite → 私有 Traefik websecureinternal）。
在该环境详情页打开「连接信息」，复制地址和 **该 worker 的独立密码**，按页面提示选择 SSL。
关闭弹窗即清除页面密码状态。新建容器的 hostnames 自动派生，kube-dns 实时路由。
已释放的环境可从详情「唤醒」，等待生命周期更新。运行版本区域仅在独立观察返回对应原因时显示「等待 Bridge 确认目标 Pod」。

### 通道错误码速查（ADR 0007 决策 6）

| 响应 | 含义 | 处置 |
| --- | --- | --- |
| `unknown paseo host`（404） | 前缀/格式不符（含 `worker-`/`paseo-` 旧前缀），或 Service 已删（purge 后） | 核对 hex12；purge 后属预期 |
| `paseo worker unreachable`（502） | released（endpoints 空）或拨号失败 | wake 或排查 worker pod |
| `Invalid Host header` | daemon 白名单不含该域名 | 存量容器语义，见下 |

### 存量容器接入（hostnames 固化，供给链不回写）

daemon `config.json` 首启固化在 PVC、reconcile 不回写——换域名后的存量容器需手动修补
（迁移方案 B 下全部 worker 重新供给、自动按新形态派生，本节仅保留通用机制）：

```bash
POD=$(kubectl -n agents get pod -l worker=<id> -o jsonpath='{.items[0].metadata.name}')
kubectl -n agents exec $POD -- sed -i 's/<老域名>/<新域名>/' /root/.paseo/config.json
kubectl -n agents delete pod $POD   # 重建重读配置
```

数据语义（live 实测）：`/workspace`、`/root/.codex`（会话）、`/root/.paseo`（配对）
三块 PVC 随容器 ID 走、pod 重建**不丢**；丢的只有容器层（手动 apt 安装、`/root` 散文件）。

## paseo 证书（cert-manager 全自动，无手动续期项）

证书：`*.agent.internal.lorelum.com`（Let's Encrypt DNS-01；cert-manager Certificate
由 infra-gitops 登记落 agents ns，单一源——**签发与续期全自动**，60 天窗口自动轮换，
替代老集群的 1Panel 手动 90 天流程，ADR 0015）。

```bash
# 证书状态巡检（READY 应为 True；Not After 为下次自动续期后到期日）：
kubectl -n agents get certificate agents-agent-internal-tls
kubectl -n agents get secret agents-agent-internal-tls -o jsonpath='{.data.tls\.crt}' \
  | base64 -d | openssl x509 -noout -dates
```

异常处置：Certificate 非 Ready 时按 cert-manager 事件排查（`kubectl -n agents get
events --field-selector reason=cert-manager 的事件名`；DNS-01 依赖 ClusterIssuer
的 CF token，属 infra-gitops 管辖面）。
（历史：`*.lorelum.com`（tls-lorelum-com，1Panel 手动签发）与
`*.worker.lorelum.com` 两条证书线已随 #193 内网化退役，退出续期清单。）

## 上游读取迁移的升级与回退（[#212](https://github.com/lorelum/agent-platform/issues/212)）

- 依 ADR 0016 先发布 tag/CI retag，再在 infra-gitops 分阶段升级 **gateway → CP**。
  升 CP 前检查新管理 GET 的鉴权、脱敏组列表/生效标记、指定 alias 模型查询与错误分类；
  升 CP 后检查两条 CP 读取接口，确认查询其它 alias 不切换数据面上游。
- 网关管理读取失败使用普通远端错误映射，不再提供旧版本能力错误码；不直读 Secret 或直连 fallback。
  回退优先只退 CP；两者都退时 **CP → gateway**。旧 CP 会恢复历史直读行为。
- 本迁移不改 RBAC。CP 仍需 `tokens.go` 的 owned IPC Secret create/get/delete/watch，
  `reconcile.go` 的托管 Secret list、孤儿 get/update/清理；`renderer.go` 仍渲染 Secret 引用。
  不可删除整个 secrets rule，也不宣称 CP 已无 Secret 权限；若未来另做权限隔离，旧 CP
  回退前需恢复相应权限。详细读取契约见两份 OpenAPI。

## IPC v2 与会话退役升级窗口

当前常驻升级与存量维护使用完整候选和显式运行组合更新，不能通过 `kubectl set image` 或 codex `framework_images` 驱动升级。迁移 `00010_retire_sessions.sql` 不可逆删除 CP 会话元数据，不删除原生历史/PVC；升级前停写并备份，回退恢复匹配的旧库和镜像，不能让旧 CP 直接读取新 schema。旧 session 入口不恢复，IPC healthy 不等于原生交互通过。


## 网关 persist-first 管理写升级与回退（#224 / #213，ADR 0019）


- **升级**：冻结管理写（配置 PUT、activate）→ 新 CP → 新 Gateway → live 核验后解除冻结。旧 CP 严格 JSON 解码拒绝 confirmation，禁止先升级网关；不得套用 #212 的 gateway → CP 读取迁移顺序。镜像/tag/infra-gitops 仍遵守 ADR 0016。
- **写确认**：CP 直接写入，不再探测旧网关能力，不支持 persist-first 之前的网关。成功响应须包含有效 confirmation，且与配置/generation 和确认源版本绑定。client 写请求预算 20s；gateway 15s 含 alias GET、排队与确认，单次源操作默认 10s 且不超过剩余预算。
- **成功/未知边界**：目标合法、确认持久化且本实例发布或已发布才成功。明确拒绝不发布；未知只做一次有界 GET，其他值不证明未写，合法目标确认可成功。无后台补写或操作账本。queued→started/canceled CAS 区分未开始超时与开始后提交未知；超时不得导致已取消排队请求迟到执行。
- **版本巡检**：`persistence` 旧 shape 的 synced/failed 是源健康，resourceVersion 是含 bookmark 的观察游标；组-only event 可推进游标而不换活跃配置。confirmation RV 是本次/当前快照发布确认源版本；同值确认可更新源版本而不变 generation/LoadedAt，不能用观察游标代替操作确认。
- **回滚**：冻结写 → Gateway 先回退 → CP 后回退 → live 核验后解除冻结。CP/Gateway 必须配套回退；完整回退明确恢复旧版本语义，不以静默 fallback 代替回滚。
- 成功不承诺全副本同步、上游可用或不被后续覆盖。发布须另行取得真实集群证据，文档和本地测试不证明已部署。

同一发布若组合网关迁移和常驻迁移：先冻结全部管理写并停止旧 CP 写者，按 #303/#304 段完成一致性备份、事实核实、完整候选登记与显式维护切换，再按本节网关顺序升级和核验。新的 CP 就位前不切换 Gateway。回退保持冻结，先处理 Gateway，再人工核对 worker/DB/CP 的数据与身份恢复边界，不把旧共享映射流程当作当前常驻升级入口。

## 网关三协议生效槽升级与回退（[#236](https://github.com/lorelum/agent-platform/issues/236)，ADR 0021 §1/§4）

- **Secret 零迁移**：`responses` 槽仍是 `upstream-base-url` / `upstream-api-key`；新槽 `chat-upstream-base-url` / `chat-upstream-api-key`、`messages-upstream-base-url` / `messages-upstream-api-key` 可缺省。新槽只配一半或取值非法与 `responses` 同规则：网关启动拒绝、运行期热载保留 last-known-good。新槽键不以 `upstream-` 开头，不会被解析为预置组。#265 起 `:8080` 按协议路由 chat/messages 槽（见下节），已配置的新槽即接收该入口流量。
- **前置**：infra-gitops 中网关 Deployment 已是 `strategy: Recreate`。
- **升级**：冻结管理写（`/v1/gateway/config` PUT、所有 activate，含新的 `/v1/gateway/protocols/*`）→ 新 CP → 新 Gateway（infra-gitops bump 网关 image tag）→ 核验后解除冻结。
  - CP/Gateway 配套升级；不再支持旧网关混版，不做能力探测或协议回落。
  - 网关是 Recreate：旧 Pod 退出到新 Pod Ready 之间 `:8080`、`:8082` 均不可用，Codex 请求与在途临时执行在该窗口失败；选低峰执行。
  - 核验：`GET /v1/gateway/config` 与 `GET /v1/gateway/upstreams` 字段与升级前一致；`GET /v1/gateway/protocols/chat/config` 与 `messages` 返回 `apiKey.configured=false`；`GET /v1/gateway/protocols/responses/upstreams` 与 `GET /v1/gateway/upstreams` 相同。
- **回退**：冻结管理写 → 先回退 Gateway → 再回退 CP → 核验后解除冻结。新网关的 `/admin/config`、`/admin/upstreams` 结构不变，混版窗口内旧 CP 读写不受影响，但按 ADR 0019 仍保持该顺序。已写入的 `chat-*` / `messages-*` 键留在 Secret 中，旧网关不读取，也不把它们当作预置组；已配置的 chat/messages 槽当前无清空接口，需要清理时由集群侧 patch 删除这两对键。
- **轮换 key**：同一预置组可能同时是多个协议的默认项；改组凭据后，对每个引用它的协议分别重新 activate（ADR 0021 代价段）。
- 真实集群升级、回退与 Recreate 中断时长未在本仓验证，证据补到 #236 / 发布 PR。

## 网关常驻三协议、空槽与模型查询（#265/#266，ADR 0022）

- `:8080` 无调用 token，服务三协议及 `/v1/models`；`:8081` 管理鉴权、`:8082` 临时授权不变。不配置常驻 token Secret、env 或 worker provider 接线。
- 仅获准常驻来源可达 `:8080`。execution Pod 不能访问常驻入口、管理面或直连上游；核对全部暴露路径和匹配的 NetworkPolicy，并实际测试，不能用策略文本代替阻断证据。CP 已不查询常驻数据面，应删除其 `:8080` 放行；替换旧 worker 标签前须同步核对供给侧与有效策略，避免断网或扩大允许集合。
- 三槽均可为空，管理面仍可用；未配置协议推理返回 `503 protocol_not_configured`。进程 `/healthz` 不代表上游推理可用；目录探测按协议分别进行，不能当作推理验收。base/key 须成对。
- 模型查询经 `/v1/catalog/upstream-models` 按 alias/protocol 只读，不聚合、不激活组。Responses/Chat 读取 OpenAI 目录，Messages 读取 Anthropic 目录；超时/分页有界，凭据不回显、不发起推理，失败不回滚默认槽。protocol 缺省 Responses，空、未知或重复值拒绝；网关 `/v1/models` 查询协议默认槽。CP 不提供数据面模型代理；GitOps 不应配置 `CONTROL_PLANE_GATEWAY_DATA_URL`。
- 发布前确认正常 CI release-retag 的目标镜像可拉取及明确操作窗口。已完成 ADR 0019 persist-first 迁移的部署，先升级网关，再升级 CP/UI；回退先 CP/UI，再网关，避免新客户端对旧网关的 protocol 查询被忽略。尚未完成 persist-first 迁移的部署先按该节完成迁移，不混用两个版本边界的顺序。
- 网关 Recreate 会中断两个数据入口并丢失临时授权。升级前停止受理新 execution，等待在途结束；CP 离线和网关重启故障测试另在获准窗口进行。重启后的旧任务由 CP 按 instanceId 变化停止，不重签。
- 回退到 Responses 必配的旧网关前，须先配置该槽；回退旧 CP 时同步恢复其8080入站（旧模型代理依赖）。查询失败不阻止保存、切换或推理；核验完成前不要将混版模型查询结果当成有效目录。
### 有限测量证据

对象为 `lorelum-core-01-admin` 上的 `baseline-v2.24`（`c6d694e`），CP、网关 Ready=1，CP imageID 与执行镜像引用一致。下表只对应该对象，不证明当前发布或新的协议上游已经验证。

| 验证 | 实测结果 |
|---|---|
| 暴露与允许来源 | 三个网关 Service 均为 ClusterIP，无 externalIPs/hostPort/hostNetwork，无指向网关的 IngressRoute；通用 worker 标签探针无 token 查询、推理均 200，未获准来源访问数据入口超时；CP 标签探针只能到管理入口，8080 超时。 |
| execution 防绕过 | 8082 可达；8080、8081、网关 Pod IP、上游、公网、节点443、API Server、两个 Traefik Service 的80/443均超时。 |
| 授权边界 | 无/错 token 401，协议/模型越权403，额度429；撤销与到期401。并发请求一个推理200、另一个429 concurrency_limit_exceeded。管理无token仍401。 |
| 模型目录 | deepseek/test-gpt 各自返回1/3个模型，不合并且默认组不变；显式chat+alias查询200，未配置chat/messages的默认目录503；空protocol400，旧CP模型端点404。 |
| 真实 Pi execution | `exe-254b3c3bde0e8f85022c2d34` 退出码0，产物available；固定CP镜像引用与部署一致。 |
| CP 离线 | 停CP后常驻和已有execution授权的真实推理均200，测试execution Pod UID不变；随后恢复CP。 |
| 网关重启 | instanceId改变，旧token401 invalid_token；CP将运行中的 `exe-d76265eabf853f2c1aa5d026` 终止为authorization_lost，旧Pod/Secret清理，无重签或重跑。 |
| 全空槽冷启动 | 临时清空默认槽并重启，三个管理视图200且configured=false；healthz200、Responses health/probe503且明确未配置、推理503；CP管理和显式alias目录查询仍200。 |
| 恢复与清理 | 原默认槽地址/指纹及默认组恢复，常驻推理再次200；CP readyz与网关healthz均200。现有worker Pod UID/Ready及核对的其他既有服务Pod未变；临时探针、备份Secret与port-forward均清理。 |

该对象仅验证 Responses，Chat/Messages 真实上游推理与连续采样的 Recreate 中断时长未验证。execution DNS 的 ENOTFOUND 不算策略阻断证据；记录中的入口阻断使用对应 Service 与节点 TCP 测试。详细脱敏证据见 #267。

## 执行 Pod 协议升级（ADR 0020 决策 6，#243）

`inputs` / `collector` 与 CP 的签名协议带版本字段，首版只有一个版本，未知版本被拒绝。因此**协议版本变化的 CP 升级**须先停止受理新 execution，等在途 execution 全部结束（或其 Pod 被删除）后再升级 CP；否则在途 Pod 里的旧 `collector` 会拒绝新 CP 的请求，产物不可用。协议版本未变的升级不受此限。出现第二个版本时，若选择保持兼容，则本节作废。


## 任务环境登记与组合准入

任务环境登记与组合准入不构建镜像或运行安装脚本；execution 受理与生命周期另见后文。

### 启用前置

- 通过现有 `/v1/framework-images` 管理 `pi` 项：repository 指向发布的 `pi-runtime`，tag 使用已完成 main CI 与 release-retag 的不可复用 `baseline-vX.Y`。CP 在准入/受理核验时解析为 linux/amd64 的固定 digest，不新增 per-framework image env。
- infra-gitops 提供独立的 `agent-admission` 命名空间，与 worker 命名空间分离；不得为准入探针设置任何网络放行策略。预先生效的 NetworkPolicy 必须同时隔离 ingress 与 egress（包括 DNS），例如空 `podSelector`、`policyTypes: [Ingress, Egress]`、空 ingress/egress。CP 检查匹配探针的全部策略；匹配的任一方向放行规则或缺少 deny-all 都使准入失败。
- CP ServiceAccount 在准入命名空间需要 `pods` 的 create/get/delete 和 `networkpolicies` 的 list 权限。准入 Pod 使用固定 digest 的只读运行时镜像卷及有容量上限的 emptyDir，关闭 ServiceAccount token 自动挂载，无 CP/模型/收集密钥、无 hostNetwork/hostPID。探针以非 root 运行，使用 drop ALL、只读根文件系统和 seccomp RuntimeDefault。
- CP 通过 `DOCKER_CONFIG=/var/run/agent-platform/registry` 读取 `agents/ghcr-pull` 只读挂载的 `config.json`，用于私有镜像元数据检查；单响应上限 4 MiB，总超时 30 秒，镜像不带 credential helper。
- kubelet 拉取镜像使用各 Namespace 的 `ghcr-pull`：`agents` 的 `control-plane`、`llm-gateway-v2`、`default` SA，以及 `agent-admission`、`agent-executions` 的 `default` SA 均通过 `imagePullSecrets` 引用。SA 变更只影响新 Pod；凭据不挂入任务容器，也不为拉镜像放宽任务网络策略。统一分发与轮换见 [GHCR 凭据指引](https://github.com/lorelum/infra-gitops/blob/main/docs/ghcr-pull-credential.md)，不依赖节点级 GHCR token。
- 配置 `CONTROL_PLANE_ADMISSION_NAMESPACE` 与逗号分隔的 `CONTROL_PLANE_ENVIRONMENT_REGISTRIES`（例如 `ghcr.io/example/tasks/`，必须带尾 `/`）。两者必须同时设置且 Kubernetes 已配置；部分配置或非法前缀启动失败。完全未配置时读接口可用，准入写接口返回 `ENVIRONMENT_ADMISSION_UNAVAILABLE`。

### 登记与重新准入

- `PUT /v1/environments/{name}`：`image` 为规范 SHA-256 digest 引用，`dependencies` 为绝对来源路径到 workspace 相对目标路径的映射。目标不可逃逸、重复或嵌套重叠。完整准入通过后才切换名称；平台拒绝或探针失败保存组合失败码但保持原指向及依赖映射。同内容且当前组合已通过时幂等返回，不运行探针。
- `GET /v1/environments` 查询当前名称；`GET /v1/environments/{name}` 同时返回该 image 的组合准入结果。
- 更新 Pi runtime 后，旧环境/新 runtime 组合不自动通过。用 `POST /v1/environments/{name}/admission` 对当前组合重新准入；无需请求体。探针返回任何错误（含基础设施不可用、超时、客户端取消）都会覆盖该 image/runtime 组合此前成功的结果；同镜像仅改依赖映射的 PUT 也遵循此规则。重新准入成功前 `Resolve` 返回 `ENVIRONMENT_NOT_ADMITTED`，但不改变已受理 execution 的 digest。输入校验、镜像元数据读取、runtime 解析及排队取消等探针前错误不覆盖已有组合结果。
- 每次准入使用与任务相同的 Pi 运行时镜像卷，在环境镜像中依次执行 `node --version`、`pi --version`、`bash -c true`，固定非 root UID 10001。失败原因由可信 kubelet 状态分类。Pod deadline 为 120 秒，成功、失败、取消及创建回复丢失均尝试删除，清理错误不会报告成功。
- 受理核验返回环境和 runtime 的固定 digest 快照，后续名称更新不改变已有快照。

### 发布核验与回滚

- 先落地静态 namespace/policy/RBAC、registry 网络权限及有效 `ghcr-pull`，再启动 CP 并配置 Pi 映射；空 placeholder 不算凭据就绪。已有环境可逐个准入，不手动 publish/push 镜像，沿 ADR 0016 发布链。
- 启用前，在执行与准入所在节点验证私有运行时 digest 可以拉取，镜像卷的 `rt` 子目录可以只读挂载并执行。当前环境使用 RKE2/Kubernetes 1.36。升级后的 CP 按记录的 UID 继续管理在途 Pod，UID 尚未落库时核验旧复制布局或新镜像卷布局。回退至只支持复制布局的 CP 前，暂停受理和准入，等待采用镜像卷的执行完成清理，再回退 CP。
- **fake 仅验证 API 行为与 Pod spec，不证明 CNI 已隔离。** 启用前须在该命名空间真实验证探针不能连接 DNS、公网、网关或 kube-apiserver，并确认无 token/Secret 挂载；网络策略变更期间停止准入。还须以 glibc+bash、musl、缺 bash 三类实际镜像核验成功/失败分类。
- CP 异常退出会打断同步准入；Pod deadline 停止探针但不负责物理删除。恢复后先按 `app.kubernetes.io/name=ap-environment-admission` 检查并清理遗留探针，再重新发起准入；不自动重跑。
- 迁移新增 `environments` 与 `environment_admissions` 两表，不预置环境。回滚 CP 可保留表；停止准入并清理探针后回退配置/镜像，不对运行中 DB 手工执行 down。

### 输入与清单预算

输入总文件内容上限之外，tar 解析器的展开预算为 `MaxTotalBytes + MaxEntries × 4096 + 1024`，覆盖扩展头、padding 与尾块；超过预算整体拒绝且不留解包残留。正常路径/文件大小/条目数限制仍独立生效。collector 的控制响应（含完整清单）不得超过协议 1 MiB 上限，超限以 `manifest_too_large` 返回 422，不提供 bundle；客户端仍保持有界读取。

CP 在一次归档遍历中校验输入包，并核对提示文件和 Pi 参数引用的常规文件。Pod 仍独立校验已签名的输入，校验通过后才写入。

## Execution 记录、契约与存储记账（ADR 0020 决策 1/5/7，#245）

执行服务已接入 Pod 编排、网关授权和 reconcile；未装配必要依赖时启动操作返回 `503 EXECUTION_UNAVAILABLE`。代码接线与局部 fake 测试不代表静态边界已部署或集群验收通过。

- **执行凭据**：env `CONTROL_PLANE_EXECUTION_TOKEN`（≥32 字节、不得等于 `CONTROL_PLANE_TOKEN`，由集群 Secret 提供）与 `CONTROL_PLANE_EXECUTION_CALLER_ID`（`^[a-z0-9][a-z0-9._-]{0,63}$`）必须同时设置或同时缺省；缺省时 `/v1/executions*` 全部 401。凭据只能调用 `/v1/executions*`，管理 token 对这些端点同样 401。幂等作用域是调用方 ID，不是 token 值。
- **产物卷**：设置执行凭据后，CP 要求独立 PVC 挂载在固定路径 `/var/lib/agent-platform/executions`（不与 SQLite 共用，由 infra-gitops 管理），不可写则启动失败。
- **固定限额（代码常量，改值走发布）**：单 execution 最多 8 个模型、10000 次请求、并发 8；活跃（未终止）execution ≤ 4；输入包沿用 Pod `inputs` 默认限制（压缩包 64 MiB、5000 条目、单文件 64 MiB、展开 256 MiB）；存储容量 8 GiB，每个活跃 execution 预留 48 MiB 产物空间。Pod 内输入/收集组件与 CP 共用固定限额，不提供独立的限额 env 覆盖；收集固定为 2000 条目、单文件 8 MiB、文件总计 32 MiB。超限直接拒绝（429，不排队）。
- **保留期限（自终止起算）**：产物 24 小时、记录 7 天。到期的产物（与输入包）先删，记录后删，每小时清理一次；记录删除后幂等键失效，同键视为新请求。产物期限结束时仍无收集结论的记录标为 `unavailable / collection_timeout` 并释放预留，迟到的产物写入被拒绝。到期后取回返回 `410 EXECUTION_ARTIFACT_EXPIRED`，记录删除后返回 404；从不重跑。未终止的 execution 不会被清理。
- **崩溃残留**：输入先落盘、后登记。CP 启动时在提供执行服务之前同步删除所有没有 DB 引用的输入/产物文件（不看文件年龄，失败即启动失败）；运行期每小时清理同样回收无引用文件，但跳过登记为进行中的写入（受理的落盘到登记之间、产物写入到标记可用之间）。当前单 CP 进程内的本地受理临界区串行执行幂等复查、容量/并发预检、输入落盘与 DB 登记，不再单独累计未登记输入的 inflight 字节；等待临界区可由请求上下文取消，registry 网络调用不持有该临界区。容量/并发超限仍直接拒绝，不等待在途 execution 结束，拒绝不产生落盘字节。
- **记账**：已落盘输入 + 可用产物 + 尚无收集结论（`artifact.reason = not_collected`）或未终止 execution 的产物预留，每次受理从 DB 重新计算，CP 重启后无需重建。
- 迁移新增 `executions` 表（含终止事实不可改写触发器）；14/15 补充取消意图、调用/依赖/CP 镜像快照和创建/资源清理记录。回滚 CP 可保留这些列，不对运行中 DB 手工执行 down；回滚前须停止受理并排空，旧版本不能接管新编排。

- **取消意图（#246 契约补齐）**：Cancel 仍返回 200 当前记录，只持久化首次 `cancelRequestedAt`，不提前终止或释放活跃名额；重复取消保持原时间。对已终止记录的取消不新增意图、不改写事实。取消意图不保证抢先于自然退出或 OOM；原始终止事实须由编排核验 kubelet 后一次性写入。该字段持久化在 migration 14，CP 重启后仍可查询；不能以取消请求成功替代 Pod 已停止的证据。

### 执行协议升级

inputs/collector 必须使用创建时 CP 镜像 digest，不能用可变 tag 替代。第一次升级前先证明新 CP 兼容在途 Pod 的签名协议；无法证明时，停止外部受理，等待所有在途 execution 终止、产物交付及 Pod/Secret 清理完成，再升级 CP 并恢复受理。首版协议仅支持 v1，未知版本拒绝，不自动协商、重签或重跑。此处是操作要求，不是已完成的集群升级验证。

### Execution 编排配置与发布核验（#246）

- 启用执行功能时，必须同时具备 Kubernetes 配置、环境准入配置、网关管理凭据、独立产物卷，以及 `CONTROL_PLANE_EXECUTION_CP_IMAGE`。后者必须是完整的 `repository@sha256:digest`，不接受可变 tag 或非法 digest；执行功能禁用时不要求该值。启动时核验网关执行 instanceId 可读取，缺失/不兼容即失败。所有凭据值只由集群 Secret 提供。
- 启动期实例核验：经受管理鉴权保护的 `GET /admin/config` 响应头读取 instanceId，不读正文、不探测上游。连接失败、单次超时与网关 503 在固定 30 秒总预算内重试；401/403、缺 ID 与其它状态（含 500/404）立即退出。日志 `reason` 为安全分类（如 `budget_exhausted/unavailable`），不含凭据、配置或响应正文；均 fail-closed，不提供执行 API。
- **发布时人工核验 CP 部署镜像与该配置引用一致。** 配置格式校验不自动证明运行镜像一致；本实现不查询自身 Pod/imageID。该引用与环境/runtime digest、依赖映射和实际调用一同固定在受理快照中，CP 更新不修改旧 execution 的镜像。
- 调用必须显式提供 `protocol/model/promptFile/timeoutSeconds`，协议/模型分别属于授权集合。提示与文件型 Pi 参数只能引用输入包内受控常规文件；参数顺序、输入摘要及固定快照参与幂等判断。重放使用原受理快照，不随环境名称、依赖或 CP 镜像更新。
- `timeoutSeconds` 为 1..3600 秒，从受理开始包含准备时间。CP 到期请求停止；Pod deadline 使用创建时剩余预算（向上取整至秒）加固定 **30 秒清理宽限**，不提供配置档位。网关授权到运行期限即过期，不因清理宽限续期；过期任务不建 Pod。CP 离线时 deadline 由 kubelet 执行，但其磁盘计量、时序及网络效果仍需集群实测。
- 创建前先持久化创建意图、授权摘要及 instanceId，再登记授权、创建每执行 Secret、创建 Pod。登记失败不建 Pod；创建回复丢失只按稳定名核验 spec/UID，不发第二次 create。重启后已存在创建意图但无法确认 Pod 时记录 `pod_lost`，不重签、重建或重跑；instanceId 变化记录 `authorization_lost` 并停止/删除旧 Pod。
- task 终止事实取 kubelet 的退出码、信号和 OOM。stop 回执不等于终止；取消意图与自然完成独立。Pod deadline 若仅终止 collector，不改写更早的 task 自然退出事实，产物仍标为期限不可用。任务未启动时取消按 CP 判定记录；无可信 task 终止状态不伪造退出码。
- 产物必须经签名和 SHA 校验、写盘登记后才交付；摘要不符时只记录期望/实际摘要，不记录响应正文或密钥。完成/失败清理均撤销授权，使用 UID precondition 删除 Pod，并确认其不存在后删除 Secret。清理未完成的已创建记录不进入记录保留删除；孤儿 Pod 按固定 labels 发现，孤儿 Secret 也按固定 labels/稳定名发现；存在 DB 时复用既有清理所有权，无 DB 时核验 UID 后撤销授权并删除。执行 namespace 的 Secret list 权限仅用于此发现。
- 产物已确认可用且 Pod 已进入 Kubernetes 删除流程时，CP 跳过 collector `/done`，继续确认 Pod 消失后回收 Secret。
- **资源归属冲突保持 fail-closed**：不同 UID 或不匹配 spec 不被接管，不删除无法确认归属的替代对象；需人工核验并处理冲突后再恢复清理。不要以重复受理、重签或强制改 DB 的方式恢复任务。

真实任务/取消/超时、链式 staged、CP 离线、网络防绕过、RKE2 ephemeral-storage 计量及协议升级须取得对应发布的现场证据；先核对静态资源就位，再启用。局部测试不等于现场验收通过。

执行失败原因排查：Secret/Pod 创建失败记录 `create_failed`，排查 API Server、RBAC 与准入拒绝；`authorization_lost` 和 `pod_lost` 分别表示授权与已创建 Pod 丢失。真实 UID/spec 冲突仍需人工处理，不收养或误删替换资源。

网关配置仅来自 K8s Secret，不提供 static 启动或 `/admin/metrics`。CP 只支持 persist-first 网关；写后确认和结果未知保护保留。上面的 `baseline-v2.24` 测量不能证明这些边界或当前版本已部署。

## 常驻环境数据保留

替换容器前，按[保留说明](../acceptance/resident-data-retention.md)确认数据位置并自行保存必要的普通数据；非持久化路径的手装工具可能丢失，不得将凭据复制到普通 PVC。Pod 内进程重启不等于滚动重建；Purge 会删除数据卷，不能用于恢复。

升级身份 Secret 方案前，停止 CP 写者并按[身份迁移手册](../acceptance/paseo-identity.md)处理已有实例：确认原身份、显式切换只读挂载、核验后清理旧 PVC 副本。缺失或冲突不得通过生成新身份或自动重建兜底；本地验证不代表现网迁移完成。

## 预置组创建与编辑分离（#328）

- 新建改为 `POST /v1/gateway/upstreams/{alias}`：地址与 key 都必填，成功 201；标识已存在返回 409，不能覆盖。不同标识允许使用相同地址与 key。
- 编辑改为同一路径 `PATCH`：缺省或 null 保留原值，显式空字符串返回 400；不存在返回 404。保留旧 key 的操作在网关内完成，控制面和浏览器不读取旧 key。网关管理面对应 POST/PATCH `/admin/upstreams/{alias}`；旧 PUT 创建/覆盖入口删除。
- 不改变 Secret 键布局、不新增持久化状态。组变更不更新协议默认槽，轮换后仍须分别 activate 需要更新的协议。`activeAlias` 仅在唯一匹配时返回；多个匹配与无匹配均为 null，不再取字典序首个。
- 地址网络矩阵、凭据校验、删除引用守卫及 resourceVersion 并发保护保留。PATCH 与外部 key 轮换冲突时，重读最新值后合并未提交字段，不能把旧 key 写回。
- 升级时冻结预置组增改：先升级网关，再升级 CP/UI，验证后解除冻结；不做旧 PUT 回退或混版写入。回退同样冻结增改，先回退 CP/UI，再回退网关；回到旧唯一性规则前，先处理同值重复组及其模型目录引用，否则旧端可能误标生效组或拒绝更新。此处只记录操作边界，未执行集群升级。
