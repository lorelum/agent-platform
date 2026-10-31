# ADR 0026: Paseo 稳定身份以专属 Secret 持久化

- **状态**：Accepted

## 背景

Paseo 的原生身份私钥不能因关闭 relay 而混入普通数据卷，整目录 PVC 造成普通状态和凭据混存。当前直连也保持原生身份完整。平台已有 Secret 注入访问密码，不重做。

## 决策

新建实例在持久化工作数据前生成符合锁定 Paseo v2 格式的 X25519 身份，存入 `<container-id>-paseo-identity` Opaque immutable Secret，按现有 managed-by/container-id/framework/worker 标签管理。原生编码/配对校验归 `internal/native/paseo`（无集群依赖），集群操作仍只在 `internal/adapters/kubernetes`。

只读 subPath 文件挂载到 `/root/.paseo/daemon-keypair.json`，静态 PASEO_HOME 固定原生读取位置，拒绝重定向绕过挂载，普通配置/历史留原 PVC。Secret 是唯一持久真源，不复制回盘、不存入 DB/ConfigMap，不自动捕获任意原生凭据。immutable 将校验后材料固定；worker 启动前只读校验实际挂载输入，避免原生解析失败时先尝试生成并写临时文件，再因只读目标替换失败。校验成功后 exec 官方入口，不加守护进程、不搬运文件。身份更换是显式维护，不依赖热更新。

释放算力保留身份，唤醒/协调/显式重启只校验复用；缺失、非法或陌生归属返回错误，不重新生成。真删除沿用两阶段归属核查并清理专属 Secret，与释放时可撤销的 IPC token 分开。身份不进入原有 K8sRefs 的 IPC Secret 槽位，命名稳定派生，不增加 DB/API。

既有实例显式迁入原身份再切挂载。没有新挂载时，普通 reconcile/wake/restart 不自动补齐或滚动；ConfigMap-only 更新仍保持非破坏性。挂载遮住旧副本不等于清理，清理须一致性核验、明确维护窗口并保留失败状态，不能自动轮换或反向备份到普通 PVC。见[迁移手册](../acceptance/paseo-identity.md)。

不改 Paseo 源码/安装包、不等待上游，不新增凭据系统或 relay/Hub/SSH 接入，不改变 PVC 身份或发布链。保留身份不等于承诺所有连接形态已验证可用。

## 理由

将第三方原生文件作为受控只读输入，比维护 fork 或同步器的责任更集中。身份仍存在符合原生读取契约，未来能力不被裁剪；immutable 和明确恢复失败防止缺失被误解释为首次创建。

## 代价 / 风险

### 正向影响

凭据与普通状态分离，依赖原版 Paseo；保留数据生命周期与算力释放解耦。

### 负向影响与接受的风险

平台需维护一项锁定版本的原生序列化，升级需真实镜像交叉验证。新增一个 Secret；不能假定 Secret 天然加密，集群 RBAC/存储加密仍由运维治理。格式错误不回退生成，可能导致启动/恢复拒绝，这是安全边界而非自动修复对象。

### 迁移 / 运营影响

先停止 CP 写者，在原 worker 可读时导入；显式停算力、切挂载并清理旧副本，再验证恢复。切换可能丢失非 PVC 环境，必须提示。Docker/client-go 证据不能替代 K8s/CSI 现场验收。
