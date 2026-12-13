# ADR 0026: Paseo 稳定身份以专属 Secret 持久化

- **状态**：Accepted

## 背景

Paseo 的原生身份私钥不能因关闭 relay 而混入普通数据卷，整目录 PVC 造成普通状态和凭据混存。当前直连也保持原生身份完整。访问密码与原生身份各自使用 worker 专属 Secret，不混用或退回共享密码。

身份标识决定客户端是否仍将重建或替换后的实例认作原 Host。它必须跨 release/wake 和 Pod 替换保持，又不能随普通卷备份、目录复制或初始化脚本隐式复制与再生成。

约束包括原生文件格式、固定读取路径、已有配对连续性与真删除责任；不能仅隐藏 relay 或增加访问密码便认为身份材料不再敏感。

## 决策

新建实例在持久化工作数据前生成符合锁定 Paseo v2 格式的 X25519 身份，存入 `<container-id>-paseo-identity` Opaque immutable Secret，按现有 managed-by/container-id/framework/worker 标签管理。原生编码/配对校验归 `internal/controlplane/native/paseo`（无集群依赖），集群操作仍只在 `internal/controlplane/adapters/kubernetes`。

Central 直连身份 `server-id` 由 CP 持久化在同一个 Secret 的独立键。新建时一次分配，存量迁移时复制旧 Paseo home 的确切 `server-id`。准入仅返回这个公开标识。Pod UID 与执行证书随 Pod 更换。

在 Central + Worker Bridge 形态下，Central 准入实际消费该 Secret 中的公开 `server-id` 与 `<worker-id>-paseo-password` 独立访问密码，传输认证走按 Pod UID 签发的短周期 `<worker-id>-bridge-tls` 叶证书（见 [ADR 0036](./0036-worker-bridge-mtls-and-terminal.md)）。`daemon-keypair.json` 仍保留只读 subPath 挂载与格式核验以维持身份完整性与历史兼容，但不作为生产 `resident-worker` 的启动前提（仅离线兼容性夹具读取）。Secret 是唯一持久真源，immutable 防止已校验材料被原地改写，不复制回盘、不存入 DB/ConfigMap。身份更换是显式维护，不依赖热更新。

释放算力保留身份，唤醒/协调/显式重启只校验复用；缺失、非法或陌生归属返回错误，不重新生成。真删除沿用两阶段归属核查并清理专属 Secret，与释放时可撤销的 IPC token 分开。身份不进入原有 K8sRefs 的 IPC Secret 槽位，命名稳定派生。直连密码另存 `<worker-id>-paseo-password` 的 `password`，32 随机字节 base64url，只在首次新建生成；release 保留，缺失/错误引用拒绝恢复，purge 同样先核查归属再删除。详情只提供按需、鉴权、`no-store` 的连接信息，不将密码放入列表、普通状态、DB、审计或日志。

既有实例的存量身份迁入须在停写维护窗口显式核验并切换，见[常驻环境与 Paseo 运维](../operations/resident-and-paseo.md#central-paseo-准入和-worker-证书)（历史 `#285` 记录见[迁移归档](../acceptance/paseo-identity.md)）。没有对应身份 Secret 或归属冲突时，普通 reconcile/wake/restart 拒绝恢复，不自动生成新身份兜底。

Central 会话按稳定实例 ID 隔离。PVC 和身份交接须保持只有一个原生数据写者。普通发布继续使用现有镜像与 GitOps bump 链路。

## 替代方案与取舍

- **随整个 Paseo HOME 存 PVC**：天然符合原生路径，但把私钥混入普通状态、导出与备份。
- **每次启动生成新身份**：不必持久保存，却破坏原生配对和稳定实例身份。
- **运行时捕获/同步原生文件**：可兼容自行生成的身份，但增加同步者、时序窗口和多份凭据。
- **专属 immutable Secret + 原生路径只读文件**：采用。平台在创建时固定身份，启动仅校验，接受格式升级需交叉验证及既有实例显式迁入的运维成本。

## 理由

将第三方原生文件作为受控只读输入，比维护 fork 或同步器的责任更集中。身份仍存在符合原生读取契约，未来能力不被裁剪；immutable 和明确恢复失败防止缺失被误解释为首次创建。

## 代价 / 风险

### 正向影响

凭据与普通状态分离，依赖原版 Paseo；保留数据生命周期与算力释放解耦。

### 负向影响与接受的风险

平台需维护一项锁定版本的原生序列化，升级需真实镜像交叉验证。新增一个 Secret；不能假定 Secret 天然加密，集群 RBAC/存储加密仍由运维治理。格式错误不回退生成，可能导致启动/恢复拒绝，这是安全边界而非自动修复对象。

### 迁移 / 运营影响

先停止 CP 写者，在原 worker 可读时导入；显式停算力、切挂载并清理旧副本，再验证恢复。切换可能丢失非 PVC 环境，必须提示。Docker/client-go 证据不能替代 K8s/CSI 现场验收。

## 重新评估条件

原生格式、读取路径或配对语义变化时，须用锁定版本与真实镜像验证。需要轮换身份时应作为显式维护重新定义客户端迁移；不能取消 immutable、复制回普通 PVC 或缺失即生成来规避失败。
