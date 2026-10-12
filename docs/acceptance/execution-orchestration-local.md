# Execution 编排：本地验证记录（#246）

日期：2026-10-12。基线：`5a50ffe935f11e7c4452407aef983ec689e36dea`；分支：`feat/execution-orchestration`。

本记录只覆盖代码与局部测试，不是集群验收，也不表示 #246 可关闭。

## 已落地

- 显式调用字段与授权集合分离；protocol/model membership、输入包常规文件路径及 wrapper flag/value 白名单校验。thinking/tools 的标量值保留 Pi 原生语义（不复制另一套工具/档位枚举）。
- 幂等摘要及受理快照固定调用顺序、限额、依赖映射、环境/runtime/CP 镜像；重放不随后续登记或配置改变。
- cancelRequestedAt 持久化首次意图，无 cancelling 状态；stop 回执不封存终止事实，原始 task 状态来自 kubelet。
- 两 init + task/collector，固定 namespace/labels、安全上下文、资源及 3Gi emptyDir 总预算；Secret 只投影需要的 key，令牌只以 task env SecretKeyRef 引用。凭据随机生成并以 hex 文本存入 Secret，避免既有 key-file loader 的 whitespace trimming 改变 HMAC key。
- DB 创建意图先于授权登记，授权成功后才创建 Secret/Pod；登记失败不创建资源。稳定名/spec/UID 核验与 UID precondition 删除，丢失创建回复或重开 DB 不重复登记/创建。
- 签名输入推送、kubelet 终止确认、收集/摘要校验、产物落盘、done、撤销与物理清理。收集失败不交付、不重跑；准备及运行期限均从受理快照推导。
- 网关 instanceId 变化撤销并停止旧 Pod，不重签；Pod 丢失/UID 替换记为基础设施失败，不接管替代对象。清理未完成的已创建记录保留，迟到的匹配 Pod 复用同一清理路径；孤儿 Pod 可发现。
- CP image 配置在启用时必填且校验不可变引用；发布时须人工核验与 CP 部署镜像一致，未加入自身 Pod/imageID 查询。
- CP 子命令沿用签名协议 v1，客户端也拒绝未知响应版本；OpenAI/Anthropic 的 gateway base URL 按仓库锁定 SDK 的原生路径规则渲染。

## 局部命令

```text
go test ./internal/k8s ./internal/execution/service ./internal/execution/protocol ./internal/storage ./internal/http ./internal/config ./internal/gatewayclient ./cmd/control-plane -count=1
npm run gen:api --prefix web
git diff --check
```

上述包的局部测试与生成命令通过。k8s 测试使用官方 client-go fake；控制协议测试使用本地已签名 HTTP peer，网关登记测试复用真实 ExecAuth。它们不证明真实容器进程、CNI 或 kubelet 的现场行为。

重点用例：`TestExecutionPodSpec`、`TestExecutionRegistrationFailureNeverCreatesPod`、`TestExecutionStopAcknowledgementIsNotTermination`、`TestExecutionAuthorizationLossDoesNotReregister`、`TestExecutionLostCreateReplyAndRestart`、`TestExecutionRestartConsumesPendingCancelWithoutResigning`、`TestExecutionPodLossAndOfflineDeadline`、`TestExecutionOfflineCollectorDeadlineKeepsEarlierTaskFact`、`TestExecutionBundleMismatchIsUnavailable`、`TestExecutionCleanupWaitsForPhysicalPodAbsence`、`TestExecutionLatePodAfterAbsenceCheckUsesExistingCleanupOwner`、`TestExecutionProductionHTTPRouteAcceptsWhenWired`。

两处复现先失败后通过：协议客户端此前接受 version=2 的已签名响应；OpenAI SDK 所需 /v1 base URL 在初始 renderer 中缺失。均复用现有契约修正，没有引入协议协商或新服务。

局部 race 尝试返回 Windows `0xc0000139`，未得到 race 检测结果，不计通过；需主会话在可运行环境补验。

## 明确未验证

- 全量 build/vet/test-race、web build 与部署回归；未查看 CI。
- GitOps #33 未部署：Flux/PSA/RBAC/ResourceQuota/NetworkPolicy/PVC 现场结果未验证。
- 完成、取消、超时的真实任务以及跨 Pod 的链式 staged/session 恢复。
- 真正停止/恢复 CP 进程、离线期间模型请求与 kubelet deadline、调度延迟和镜像拉取时序。
- :8080、公网、kube-apiserver 防绕过，:8082/DNS 连通与 inputs/collector ingress 隔离。
- RKE2 ephemeral-storage/emptyDir 计量，原型首次 bundle SHA 不符的真实复现与定位；本地只覆盖摘要不符时拒交付。
- 第一次协议升级及人工镜像一致性核验。

未 commit/push、开 PR、部署、发布、关闭 issue 或派发下级。上线验收仍由主会话安排并补充真实证据。
