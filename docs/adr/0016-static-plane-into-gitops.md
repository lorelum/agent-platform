# ADR 0016: 部署治理边界重构——静态面纳入 infra-gitops（Flux），动态面留控制面

- **状态**：Accepted（方向 2026-09-26 拍板；**执行时点 = RKE2 迁移验收后**，实现随 Issue #198 的 PR 序列合入）
- **日期**：2026-09-26
- **决策者**：jianghan（初始"不纳入"决策的自我修正：变更频率实为纳入论据）
- **关联**：Issue #198（对齐与验收）、lorelum/infra-gitops#6 与 PR #7（现行飞地边界的登记，本决策修订其描述）、`deploy/baseline/scripts/apply.sh`（退役对象）、`deploy/platform/`、`deploy/baseline/manifests/`（移库对象）
- **修订**（非 ADR 级取代）：infra-gitops#6 / PR #7 登记的治理边界——`agents` ns 整体自管飞地、静态面由本仓库 `apply.sh` 部署。无既有 ADR 决策点被取代：ADR 0008（CP 常驻化形态）与 ADR 0015（暴露面 / 证书 / hostname 前缀 / 上游矩阵）全部继续有效，变更的只是**部署者与发布链**

## 背景

### 问题

infra-gitops#6 / PR #7（治理登记）与本仓库 `deploy/` 基线确立的现状：`agents` ns 为治理登记的自管飞地——静态面（control-plane / llm-gateway / worker-router / IngressRoute / TLSOption）由本仓库 `apply.sh` 部署并人工执行，动态面（per-worker 的 Deployment/Service/PVC×3/ConfigMap/IPC Secret）由控制面运行时按 SQLite 期望态供给；infra-gitops 在该 ns 仅登记一张通配证书。

初始不纳入的理由是"agent-platform 仓库变更频繁，纳入会让每次发布多一个跨库 PR"。重新评估后该理由不成立：**变更越频繁，手动 apply 的漂移面越大**（忘了 apply、apply 错版本、集群手动改动无人纠正——RKE2 迁移全程只能靠 runbook 纪律硬守，即是此风险的一次全尺寸展示）；而双仓库发布（服务仓库出 tag → GitOps PR bump image → Flux rollout）是 infra-gitops 生态所有服务的既有常态，agent-platform 并无特殊性。

### 约束与决策驱动

- worker 动态对象的唯一真源是控制面 SQLite 期望态（分钟级建删），Git 无从持有——任何"全量纳管"方案必然与控制面 reconcile 冲突（Flux prune 会删除它不认识的 worker 对象）
- Flux 的 kustomize 渲染无法引用不在 Git 里的集群对象——`apply.sh` 的 `__NODE_IP__` 运行时渲染（sed 占位符）没有等价物，相关 NP 规则必须先静态化
- Flux reconcile 走 server-side apply，按字段管理所有权——Git 声明的字段会把手动操作顶回（scale、set env 类 runbook 一等动作受威胁）
- 密钥红线（AP-11）：Secret 值全程集群侧，GitOps 化不改变密钥持有者
- 时机纪律：一次一变——RKE2 迁移窗口先行，本决策在迁移验收后执行

## 考虑的选项

### 选项 A：静态面纳入 infra-gitops，动态面留控制面（双层模型，本决策）

- 方案：CP/网关/router/IngressRoute/TLSOption 的 manifests 移入 `apps/prod/agents/`（Certificate 已在）；worker 对象留控制面；本仓库 `deploy/` 退为镜像构建线 + 密钥脚本 + runbook；发布链双仓库化
- 优点：漂移防护（发布频率越高收益越大）；灾难重建缩短（Flux 拉回静态面，只剩灌 DB + 密钥）；多环境未来兼容（复制 Git 目录 + overlay）；infra-gitops 治理模型统一（飞地例外消除）
- 缺点 / 风险：发布跨库（时序协调，提前 bump = ImagePullBackOff 自愈但有告警噪音）；env 热调变 PR（live patch 退役）；首轮接管存量对象需字段对拍；worker 线发布路径变长
- 迁移与回退：迁移 = 移库 + Flux 接管（字段对拍验收）；回退 = manifests 搬回本仓库 + apply.sh 恢复（Git 历史 dual 持有，回退可行）

### 选项 B：维持现状（整 ns 飞地 + apply.sh）

- 方案：不变
- 优点：单仓闭环发布（一个 PR 看全代码 + manifest + tag）；live patch 一等公民；无跨库协调
- 缺点 / 风险：漂移零防护（本 PR 序列期间全程依赖纪律）；灾难重建依赖人工执行脚本；多环境时静态面管理成本按 ns 线性增长；"频繁变更"的初始理由经评估反转（变更频率放大的是 B 的风险而非成本优势）
- 迁移与回退：不适用（被否决）

### 选项 C：全量纳入（含 worker 对象）

- 方案：worker manifests 也进 Git
- 缺点 / 风险：worker 对象真源在 SQLite 期望态，Git 持有的只能是过期快照；Flux reconcile/prune 与控制面 reconcile 双写打架（互相"修复"对方管理的对象）
- 迁移与回退：不适用（不可行，被否决）

## 决策

采用**选项 A**，边界与设计如下：

1. **静态面入 Flux**：全部静态 manifests 移入 infra-gitops `apps/prod/agents/`（kustomize namespace 注入与 label 按其惯例重构）；Flux 常态 reconcile + 漂移收敛。**ns 与 CP 数据卷归属**：`namespace.yaml` 与 `control-plane-data` PVC 随静态面入 Git——Namespace 属 kustomize-controller 的 cluster definition（staged apply 先行批并等待就绪），结构性消除 missing-ns 导致 apps root 整批 withheld 的失败模式（迁移窗口实测：已合入的 newapi `:3000` 在 ns 建立前持续 withheld，ns 建好后 10s 收敛）；两者必须打 `kustomize.toolkit.fluxcd.io/prune: Disabled`——防止 kustomization 文件列表误删触发 prune 级联（ns 删除带走全部对象；**PVC 是 SQLite 期望态真源的物理载体，误删不可恢复**）。注意该标注只保护"从文件列表移除"这一条路径（v1.9.5 deleteObjects 的 Exclusions 语义，EqualFold 大小写不敏感），**不防人工 `kubectl delete`**——人工删除防线仍只剩纪律
2. **动态面留控制面**：worker 的 Deployment/Service/PVC×3/ConfigMap/IPC Secret 由控制面按期望态供给，infra-gitops 不登记、不 prune（边界 = kustomization 文件列表，git 显式可见）
3. **egress 6443 形态 = `ipBlock(节点IP)/32` 字面值进 Git（2026-09-26 判定实验定稿；原"选择器化"设想证伪）**：Calico post-DNAT 求值下，nsSelector+podSelector 打不中 hostNetwork apiserver static pod——正负双测实证（ipBlock 基线 401 通 / 选择器形态超时 / 删规则超时，负向对照排除"策略未生效"假阳性），且选择器所用 label **经实查确在该 static pod 上**（`component=kube-apiserver` + `tier=control-plane`，实验①步）——排除"label 不存在"的另一解释，机理结论可证伪地封闭。多控制面未来兼容性让位于实验事实；节点 IP 字面值进 infra-gitops manifest（该仓 actions-runner 先例），附"节点更换时更新"维护注释（**全仓共三处节点 IP 字面值：本面 6443 / 8081 两规则 + actions-runner 既有 /32——更换清单随 PR2 落其 README**）；`__NODE_IP__` 退役语义收窄为 **apply.sh 的 sed 运行时渲染退役**（非选择器化）。**连带修订**：admin 面 ingress NP 的 `ipBlock(节点IP):8081` **保留**——原"删除 + 探针集群内化"的动机（静态化必须）随选择器方案失效而消失，verify.sh 的节点 curl 与 `kubectl get --raw` apiserver proxy 路径（源 IP 同为节点 IP）均不变。实验方法学教训（记入 #198）：NP 探针 label 必须匹配该 NP podSelector 的真实键——egress NP 是 `app=llm-gateway-v2`（首轮误用 `app.kubernetes.io/name=` 未命中策略，负向对照逮住）；数据面 ingress NP 是 `app=codex-worker`（runbook 3.2③ 所用，正确）
4. **字段级硬约束（SSA 陷阱规避）**：① CP manifest **省略 `replicas`**——scale 0/1 是迁移灌库与单写者纪律的一等动作，Git 声明该字段会被 server-side apply 顶回；② env 全量进 Git，live patch 退役——字段所有权不可分裂（一半 Git 一半手动必然打架），紧急逃生门 = `flux suspend`（记入 runbook）
5. **发布 SOP 双仓库化**：本仓库发布 PR 管代码 + tag 预引；infra-gitops PR bump image → Flux rollout；worker 线 `WORKER_IMAGE_TAG` 变更集中在 infra-gitops 单 PR（CP rollout → reconcile 滚 worker）。三线统一 tag 语义不变，执行载体拆两库。**保质期标注**：框架→worker 镜像映射内化为 CP 配置（#198 已记）后，`WORKER_IMAGE_TAG` 退出静态面，本条 worker 部分由该设计取代
6. **apply.sh 退化**：删部署步骤（含网关分阶段切换/selector 回弹的历史逻辑——nginx 退役后无切换对象，历史使命完成）；保留 bootstrap-secrets.sh（密钥集群侧校验）与 verify.sh（**探针路径不变**——决策 3 修订的连带结论）；rollback 语义 git 化（git revert）
7. **不做**：worker 动态对象入 Git；密钥入 Git；多环境 overlay（触发条件出现时另议）；迁移窗口内执行任何本决策内容

## 理由

- 收益与发布频率正相关：agent-platform 处于高频迭代期，恰是手动部署风险最大、Flux 收益最大的阶段
- 灾难重建与审计统一到 infra-gitops 的 Flux 能力（reconcile 记录、健康检查）
- 双层模型的边界在 git 里显式（kustomization 文件列表），比"整 ns 飞地"的 README 段落描述更精确、更可校验
- `__NODE_IP__` 的占位符退役（manifest 纯静态化）即使不纳入也值得——纳入使它成为必然而非可选（原设想"选择器化"已实验证伪，定稿形态 = 字面值进 Git，见决策 3）

## 后果

- **正面**：漂移自动收敛；发布与集群实态的偏差有系统兜底；core-01 级灾难的重建路径缩短为"Flux 拉回 + 灌 DB + 密钥管道"；未来多环境零静态面重复管理；agent 平面的 internal ingress 契约纳入 infra-gitops CI 校验器覆盖（HTTP/HTTPS 成对、TLSOption internal、证书覆盖 host——本仓库现状无任何自动化检查；当前 HTTPS-only 不被驱动不误判，未来加 webinternal route 即自动生效）
- **负面/风险**：发布时序跨库协调（提前 bump image = ImagePullBackOff，Flux 重试自愈但有告警噪音——SOP 注明顺序）；env 热调半径从分钟（set env）变 PR（固有代价，flux suspend 为紧急门，**resume 会把 suspend 期间的手改收敛回 Git**——runbook 记明）；首轮接管存量对象需一次字段对拍（SSA ownership 迁移）；worker 镜像升级路径变长，按发布频率计次付出；ns/PVC 获得 Flux prune 权（`prune: Disabled` 缓解，防线 = 标注 + kustomization 文件列表评审纪律）；节点 IP 字面值入 Git（6443 实验定稿的必然）——单节点事实进 Git，节点更换需人工更新 manifest（维护注释兜底）
- **不变**：worker 供给与生命周期语义（ADR 0006）；网关形态与 Secret 热载（ADR 0003/0004）；暴露面与前缀（ADR 0015 其余决策）；HTTP/IPC 契约；密钥集群侧持有

## 验证

- **接管拆两步**（diff 归因干净是"零非预期字段变更"的前提）：PR1 = 已静态对象（CP〔去 replicas〕/router/IngressRoute/TLSOption/ns+PVC〔prune Disabled〕）+ 首轮 SSA 接管字段对拍；PR2 = 网关 manifest 迁移 + NP 的 `__NODE_IP__` 换节点 IP 字面值（**admin :8081 规则保留、verify.sh 探针路径不变——PR2 范围较原计划缩减**）。每轮接管前 `flux diff kustomization`（只读 server-side dry-run）对拍，**重点核对 CP env 全量**——live-only 值在 SSA force-apply 下必被 Git 顶回（CONTROL_PLANE_MAX_CONTAINERS 的"live 已 set env 20"注释即历史存在 live-only 值的实证）
- 首轮接管：Flux reconcile 后与迁移实态**零非预期字段变更**（SSA 冲突告警逐条判定）
- 反向验收：手动 scale 0 在 reconcile 周期后保持（replicas 未被顶回）；手动改 env 被下轮 reconcile 收敛回 Git 值
- egress 6443 判定实验：**已完成（2026-09-26），结论 = 保留 ipBlock /32 字面值**（见决策 3）；实验窗口网关 Secret watch 零扰动（既有长连接靠 conntrack 存续穿过短阻断窗；日志顺带实证迁移 token patch 的热载 generation=2 记录）
- 第一次真实发布（v-next tag）双仓库 SOP 全链演练（tag → retag → infra-gitops PR → Flux rollout → worker reconcile 滚动）
