# ADR 0034: CP 原生 GitHub CLI 网页授权替代手工 PAT

- **状态**：Accepted
- **日期**：2026-10-31
- **决策者**：项目维护者
- **关联**：[#343](https://github.com/lorelum/agent-platform/issues/343)、#338、`contracts/http/control-plane.yaml`
- **部分取代 / Supersedes ADR 0033**：仅取代决策 2 的 GitHub「轮换政策」及迁移/运营影响中的「当前 PAT」凭据方案，改为 OAuth 网页授权与当前共享 OAuth 凭据。#338 的手工录入/轮换入口一并退役；0033 的四领域、薄协调和共享引用所有权不变。历史正文不改写，#340 长期架构资产不关闭。

## 背景

### 问题

#338 已提供命名 GitHub 配置、数字账号、共享 Secret 和显式 worker 选择，但要求用户自行创建、录入及轮换 PAT，不能从平台完成网页登录。继续保留两条入口会产生两种凭据身份、不同仓库权限边界和迁移歧义。

### 约束与决策驱动

维护者已选择 gh 2.97.0、原生 GitHub CLI OAuth App、device flow 和无固定到期日的 OAuth token。CP 为非 root、无 shell 的 distroless；不能把宿主登录、keyring、普通容器可写层或 PVC 作为 Secret 外的凭据持久副本。取消/超时与 Secret 写入不是分布式事务；未知写入必须与失败、成功和安全取消分开。浏览器不能接触 device_code、access token 或未经筛选的原生输出。

## 考虑的选项

### 选项 A：CP 容器内受控原生 gh，复用运行时 tmpfs（采用）

- 固定二进制随 CP 镜像交付；每次尝试独立内存目录和白名单环境，不增加服务/Pod。
- 原生 CLI 拥有 OAuth 协议与 GitHub CLI 应用身份，平台只处理安全进度、稳定账号、实际 scopes 与 Secret 保存。
- 代价是需要验证最终运行时的 tmpfs/非 root 布局，并固定原生输出解析；取消必须终止并等待子进程。
- 存量保留普通配置与引用，但退役旧 Secret，必须重新授权；凭据迁移不可通过普通 DB 回退逆转。

### 选项 B：Go 内直接实现 GitHub device flow

- 可以直接读取结构化 challenge、过期及轮询状态，不管理原生登录文件。
- 需要平台接管 OAuth 协议、轮询和原生应用身份的使用，偏离本次已选的受控原生 gh 边界；维护两种登录行为没有当前理由。
- 同样无法安全地把存量 PAT 宣称为 OAuth；回退仍需明确凭据方案。不采用。

## 决策

1. `assembly/connections` 拥有命名连接、稳定数字 account ID、授权尝试及共享引用/删除政策；`adapters/github` 拥有 gh 进程和 GitHub HTTP；`adapters/kubernetes` 拥有 Secret；SQLite 只存公开元数据/引用。`controlplane` 继续复用原创建、维护切换和资源对拍，不拥有第二套授权/worker 生命周期。
2. CP 与公共 worker 基座构建时固定交付 gh 2.97.0，使用相同发布校验和；无运行时下载。CP 登录使用非交互 `--web --hostname github.com --git-protocol https --skip-ssh-key --insecure-storage`，不传额外 scopes，不执行 Git helper 配置/SSH 上传。worker 不执行 `auth login`，只消费共享 Secret。
3. 复用容器 `/dev/shm`，启动实际验证 tmpfs，并使用私有 `0700` 的 `/dev/shm/agent-platform-github`；不新增可选路径配置或默认要求额外卷。每次尝试 `MkdirTemp` 独立目录，HOME/GH/XDG/TMP 均指向该目录，stdin 为 `/dev/null`，环境不继承 token、宿主登录、系统 keyring session、代理/debug 或浏览器。`--insecure-storage` 的临时文件只允许存在于该内存目录。进程退出后删除目录，再接触保存流程；清理失败不报告成功。CP 信号关闭取消待授权进程、等待清理；保存已派发则等待有界结果。重启不恢复尝试，启动清理同 Pod tmpfs 残留。无 tmpfs 或版本错误启动失败，不降级磁盘。
4. 原生 GitHub CLI OAuth App 的基础请求 scopes 为 `repo, read:org, gist`。授权前用紧凑结构化字段呈现应用、scopes、OAuth repo 仓库范围和组织/SSO 边界；OAuth 不保留细粒度 PAT 的限定仓库范围。服务端核对 `/user` 的数字 ID 与 `X-OAuth-Scopes`（包括 GitHub 归一化的组织 scope），将实际授予集合作为非敏感结果展示。不把账号/scopes 检查或 Secret 保存当作特定仓库权限证明。
5. HTTP 采用调用方 UUID 的 `PUT /v1/github-authorizations/{id}`，name/configId 恰选一个；同进程内同 ID/输入只回读，不重放。新建先登记待授权配置，取消/失败保留待授权，不制造成功。GET 查询，DELETE 在保存前取消并等进程清理；原生输出仅固定格式验证码和固定 GitHub verification URI 可进入浏览器。其余输出丢弃，token 仅服务端读取。最长等待 15 分钟，没有 refresh token/offline_access/后台定时刷新。
6. 授权尝试使用最小内存状态：starting/waiting/checking/saving/succeeded/failed/cancelled/expired/unconfirmed。同配置活跃尝试互斥；取消/期限在 Secret 保存边界前再次检查，迟到结果不能写。其他数字账号拒绝；同账号更名可更新公开 login。保存派发后的取消只回读状态，不冒称旧凭据未变。写入错误若不能确定被拒绝则保留 unconfirmed，不重放、不补偿删除；当前进程阻止该配置再次授权/删除，由维护者核对并在旧 CP 退出后显式开始新尝试。Secret 更新保留 resourceVersion，迟到旧请求不能覆盖已成功的新写入。没有通用恢复、队列或后台同步框架。
   仅 OAuth Secret 保存通过专用请求上下文禁用 client-go `Retry-After` 隐式重试并拒绝重定向；否则首次可能已写入，重放后的冲突会掩盖未确认。其他 Kubernetes 操作不变，以本地 HTTP 请求回归覆盖单次派发，不新增通用重试/恢复框架。
7. 凭据唯一持久真源为 `<config-id>-oauth` Secret 的 `token`；普通 DB 不保存凭据、原生登录库或授权尝试。共享 Secret 无 worker owner；未绑定 worker 无供给。重新授权只更新同一 Secret，不更新 Pod/程序/会话。创建选择、显式维护切换/断开、共享删除守卫、purge、Pod 替换及 release/wake 的原选择/数据/身份边界继续成立，实际投影及仓库采用另行证明。
8. 迁移 22 保留配置 ID、account ID、login 与所有 worker FK，改为 OAuth Secret 引用，绝不复制/重新标记旧 PAT。启动退役平台专属 `-pat` Secret，失败即报错；未重新授权者待授权并失败关闭。手工 PAT POST、pat fields、rotate、旧方法/专属 UI 和失效测试/当前文档全部删除，不留兼容入口。历史 ADR、已执行迁移与验收记录保留历史事实。

## 理由

已有共享配置、Secret 投影、版本能力检查、维护/revision 及 reconciler 足以保持 worker 边界。必须新增的仅是原生授权执行与尝试终态：没有独立目录会串登录，没有保存边界保护会将取消/未知误报为旧凭据安全，没有数字账号核对会替换共享身份。复用运行时 tmpfs 避免额外配置/部署协调；启动检查而非推测内存文件系统。独立 OAuth Secret 名使旧 PAT 不能被恢复链路暗中继续使用。

## 代价 / 风险

### 正向影响

用户从平台网页登录，普通存储及浏览器不接触长期 token；worker 继续使用原受管 gh/Git helper、共享选择与资源恢复能力，不增加授权服务或刷新生命周期。

### 负向影响与接受的风险

- 原生版本/输出是受约束的集成边界，升级必须验证输出和最终镜像；未知输出不转发或猜测。
- `/dev/shm` 是否可写、是否 tmpfs 必须在最终容器/Pod 规范验证。只读核对 infra-gitops `apps/prod/agents/control-plane.yaml` 的静态规范为 Recreate、UID/GID/fsGroup 1000，未覆盖 `/dev/shm`，未发现必须新增卷的静态差异；这不是实际 CRI 挂载证据。若运行时确实移除它，该文件 CP Deployment 的最小依赖是 memory emptyDir 挂到 `/dev/shm` 并允许 UID 1000 写入；本仓不复制已移库清单，不声称已验证真实部署。
- 内存尝试在 CP 重启后丢失；404 不能证明未写入。未确认保存不自动恢复，接受维护者核对/显式新授权的运维边界。
- Secret 投影最终一致；平台删除/解绑不能即时抹除旧 Pod 投影，也不等于 GitHub 撤销。OAuth 的 repo 范围与原细粒度 PAT 不等价。

### 迁移 / 运营影响

升级前冻结写入、release 有引用的 worker 并等待 Pod 停止，再停 CP/备份普通 DB。迁移后核对保留的选择与角色卷/身份，在原配置以同一数字账号重新授权，随后显式 wake 原先运行的 worker；未授权者保持失败关闭。不得仅删除 Secret 就宣称旧 Pod 已停用旧凭据。

回退先停工/停 CP，恢复匹配旧版本的升级前 DB/镜像映射，不混版写入。Down 仅恢复旧引用名，不恢复已退役凭据、不撤销 OAuth；没有另行授权的凭据恢复方案就保持未授权，不承诺授权无损回退。任何步骤不删除 worker 数据/PVC 或稳定身份。完整步骤与验证命令见 [运维手册](../operations/ops-runbook.md#github-网页授权与-worker-供给343)。

受控进程、HTTP 与 client-go fixture 只证明相应局部行为，不代替真实 GitHub OAuth、组织授权和仓库验收。

## 何时重新评估

- gh 升级改变 device flow、基础 scopes、非交互输出或 token 保存行为。
- 最终运行时不再提供可写 tmpfs，或授权需要多个 CP 副本共享尝试/并发写入；不能直接扩展当前内存模型。
- GitHub 应用身份或组织政策要求 GitHub App、Enterprise 或有固定期限的凭据；需新 issue 对齐，不自动扩权/刷新。
- 未确认保存的人工核对成为实际高频运维问题；再决定是否需要持久操作回执，不预建恢复框架。

## 证据与关联

- [#343](https://github.com/lorelum/agent-platform/issues/343)、[ADR 0033](./0033-domain-ownership-and-controlplane.md)、[ADR 0016](./0016-static-plane-into-gitops.md)。
- [gh 2.97.0 原生登录](https://github.com/cli/cli/blob/v2.97.0/pkg/cmd/auth/shared/login_flow.go)、[GitHub CLI 应用及基础 scopes](https://github.com/cli/cli/blob/v2.97.0/internal/authflow/flow.go)。
- [GitHub device flow](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/authorizing-oauth-apps#device-flow)、[token 撤销与过期](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/token-expiration-and-revocation)。
