# Execution 编排本地证据边界

> **历史基线快照（`5a50ffe`）**：仅记录 `#246` 合并时的局部本地测试边界（如当时 `emptyDir` 预算为 3Gi，现已随只读 Pi 镜像卷演进），不代表当前构建或集群验收状态。

证据对象：基线 `5a50ffe935f11e7c4452407aef983ec689e36dea` 的局部测试。它不代表当前构建或集群验收通过。

## 覆盖行为

- 显式调用字段与授权集合分离；protocol/model membership、输入包常规文件路径及 wrapper flag/value 白名单校验。thinking/tools 的标量值保留 Pi 原生语义（不复制另一套工具/档位枚举）。
- 幂等摘要及受理快照固定调用顺序、限额、依赖映射、环境/runtime/CP 镜像；重放不随后续登记或配置改变。
- cancelRequestedAt 持久化首次意图，无 cancelling 状态；stop 回执不封存终止事实，原始 task 状态来自 kubelet。
- 两 init + task/collector，固定 namespace/labels、安全上下文、资源及 3Gi emptyDir 总预算；Secret 只投影需要的 key，令牌只以 task env SecretKeyRef 引用。凭据随机生成并以 hex 文本存入 Secret，避免既有 key-file loader 的 whitespace trimming 改变 HMAC key。
- DB 创建意图先于授权登记，授权成功后才创建 Secret/Pod；登记失败不创建资源。稳定名/spec/UID 核验与 UID precondition 删除，丢失创建回复或重开 DB 不重复登记/创建。
- 签名输入推送、kubelet 终止确认、收集/摘要校验、产物落盘、done、撤销与物理清理。收集失败不交付、不重跑；准备及运行期限均从受理快照推导。
- 网关 instanceId 变化撤销并停止旧 Pod，不重签；Pod 丢失/UID 替换记为基础设施失败，不接管替代对象。清理未完成的已创建记录保留，迟到的匹配 Pod 复用同一清理路径；孤儿 Pod 可发现。
- CP image 配置在启用时必填且校验不可变引用；发布时须人工核验与 CP 部署镜像一致，未加入自身 Pod/imageID 查询。
- CP 子命令沿用签名协议 v1，客户端也拒绝未知响应版本；OpenAI/Anthropic 的 gateway base URL 按仓库锁定 SDK 的原生路径规则渲染。

## 局部证据

该基线的 Kubernetes、execution service/protocol、storage、HTTP、config、gateway client 与 CP 局部测试及 web 类型生成有通过记录。Kubernetes 测试使用官方 client-go fake；控制协议使用本地已签名 HTTP peer，网关登记复用 ExecAuth。它们不证明真实容器进程、CNI 或 kubelet 的现场行为。


## 明确未验证

- 全量 build/vet/test-race、web build 与部署回归；没有对应 CI 证据。该基线 Windows race 执行返回 `0xc0000139`，不计通过。
- Flux/PSA/RBAC/ResourceQuota/NetworkPolicy/PVC 现场结果。
- 完成、取消、超时的真实任务以及跨 Pod 的链式 staged/session 恢复。
- 真正停止/恢复 CP 进程、离线期间模型请求与 kubelet deadline、调度延迟和镜像拉取时序。
- :8080、公网、kube-apiserver 防绕过，:8082/DNS 连通与 inputs/collector ingress 隔离。
- RKE2 ephemeral-storage/emptyDir 计量，原型首次 bundle SHA 不符的真实复现与定位；本地只覆盖摘要不符时拒交付。
- 第一次协议升级及人工镜像一致性核验。

上线须在获准环境补充真实证据；本地 fake 和已签名 HTTP peer 不替代现场验收。
