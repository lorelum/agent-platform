# Paseo 身份 Secret 与存量迁移（#285）

> **历史基线迁移记录**：本页记录早期每 Worker 独立 Paseo daemon 阶段的 `#285` 身份 Secret 迁移边界，**不代表当前生产运行拓扑**。生产常驻镜像已切换为 Central Paseo + Worker Bridge（不再在容器内启动独立 Paseo daemon），现行身份、`server-id` 与 mTLS 证书规则见[常驻环境与 Paseo 运维](../operations/resident-and-paseo.md#central-paseo-准入和-worker-证书)。

身份设计见 [ADR 0026](../adr/0026-paseo-identity-secret.md)。本页仅保留历史迁移记录，不提供已退役的导入工具或从 Git 恢复旧脚本的运行指引。

## 当时实现与边界（历史）

新建常驻实例在任何 PVC/Deployment 创建前，生成 Paseo 0.7.2 v2 X25519 身份并保存到 `<container-id>-paseo-identity`（Opaque、immutable）Secret。`daemon-keypair.json` 以只读 `subPath` 文件挂到 `/root/.paseo/daemon-keypair.json`，静态 `PASEO_HOME=/root/.paseo` 绑定实际读取位置；普通 Paseo 状态仍用原 PVC。平台验证版本、编码、密钥长度及公私钥配对，不记录内容。

专属 Secret 的 managed-by/container-id/framework/worker 标签沿用资源归属；采用接管名称时 worker 标签是实际 Deployment 名，不改变原 PVC/对象名。不与可释放的 IPC token 共用 Secret，不存入 SQLite、ConfigMap 或配置快照。Release 保留身份；wake、reconcile、restart 只读校验，缺失/冲突/非法停止，不重新生成。Purge 两阶段归属核查后同时删除身份 Secret。

immutable 防止已校验材料被原地改写；subPath 不依赖热更新。worker 在每次启动 Paseo 前只读校验实际输入，非法即退出，避免原生解析失败后的临时重生写入；通过后 `exec` 官方 supervisor 入口，PID 托管与停止语义不变。身份更换是显式维护，不是配置激活的一部分。仍不启用 relay/Hub/SSH，不改 Paseo 安装包，不增加后台凭据同步或新服务。

**旧实例不会被自动迁移。** 常规 reconcile/restart/wake 遇到缺失身份挂载会拒绝，而不是补挂载并滚动 Pod。ConfigMap-only catalog 更新继续可用，且不写 Pod 模板。身份挂载成功只遮住原文件，不等于旧 PVC 中的副本被删除。

## 迁移前提

仅在批准的维护窗口执行。先冻结管理写并停止 CP 写者，避免与资源协调竞争；读取源身份期间保留旧 worker。替换 Pod 会中断交互，非 PVC 的工具/配置可能丢失。不要因配置生效失败自动进入本流程。

确认目标实例/namespace/Deployment/PVC 归属，使用当前锁定且可拉取的 worker 镜像。不要备份凭据到普通磁盘、终端记录或工单；不要开 shell tracing、kubectl debug 日志，或输出 Secret YAML。集群 Secret 的访问、存储加密和备份权限仍须由管理员治理，Secret 本身不等同于绝对安全。

### 1. 确认原身份与目标 Secret

维护者须通过批准的受限通道读取并验证原身份，再保存到归属明确的 immutable Secret；不输出原值、不写普通文件、不自动生成新身份。源文件缺失、符号链接、损坏，或已有 Secret 归属/原字节不一致时停止。没有 Running Pod 时使用批准的离线 PVC 维护方式，不调用新建接口代替迁移。

仓库不提供自动导入入口。未完成原生格式、公私钥配对和字节一致性核对前，不进行下列挂载切换。

### 2. 明确停止 worker，再切换挂载

确认导入成功后，将该 Deployment 缩至 0 并等待所属 Pod 全部消失，PVC 保留。不要使用 purge。

在原 Deployment 上**仅**添加以下卷和挂载（Secret 名用真实 container-id；其他现有字段不归一化、不重建 PVC）：

```yaml
# spec.template.spec.volumes 中增加
- name: paseo-identity
  secret:
    secretName: <container-id>-paseo-identity
    defaultMode: 0400
    items:
    - key: daemon-keypair.json
      path: daemon-keypair.json

# 原 worker container 的 volumeMounts 中增加
- name: paseo-identity
  mountPath: /root/.paseo/daemon-keypair.json
  subPath: daemon-keypair.json
  readOnly: true
```

同时将原 worker container 的 `PASEO_HOME` 设为静态 `/root/.paseo`（不得重复或引用 Secret 覆盖）；平台以此绑定实际身份读取位置。

更新时使用原对象 resourceVersion 作并发条件，保持 replicas=0；若已存在同名卷/同目标挂载而内容不同则停止，不叠加第二套挂载。此变更由管理员显式执行，CP 不代做。核查 deployment selector、PVC 引用、镜像及普通数据均未变。

### 3. 显式清理原 PVC 中被遮住的身份副本

原 worker 保持 0 副本。使用一次性维护 Pod，将**同一 paseo PVC**挂到 `/state`，将身份 Secret 以只读目录挂到 `/identity`；使用锁定 worker 镜像、与原工作负载一致的卷访问/用户命名空间设置，禁用服务账户 token 自动挂载。不要启动 Paseo，不要并发挂载读写业务 Pod。

该维护容器只执行下列逻辑，成功只输出固定标记：

```python
import pathlib
old = pathlib.Path('/state/daemon-keypair.json')
reference = pathlib.Path('/identity/daemon-keypair.json')
if old.is_symlink():
    raise RuntimeError('unexpected legacy identity link')
if old.exists():
    previous = old.read_bytes()
    if previous and previous != reference.read_bytes():
        raise RuntimeError('identity differs; stop without deleting')
    old.unlink()
print('legacy identity removed or already absent')
```

等待维护 Pod 成功并删除它，再恢复该实例的期望副本。不得将原值再复制成 `.bak`。文件删除不代表存储快照/底层介质安全擦除；已有快照/备份须按其凭据管理政策处理，不在本工具内自动扫描。

### 4. 验证与恢复 CP

在可控环境先验收，再做生产维护：

- 原生身份公钥与导入前一致，`server-id`、普通用户配置、工作区和历史不变；不输出私钥。
- 原有客户端直连及原生模型列表可用，IPC 注册正常；目录与逐会话 Reload 分别确认，不重启共享 daemon 或替换 Pod 来掩盖失败。
- 在没有 Secret 文件覆盖的维护视图中，旧 PVC 不再含私钥副本；存在空挂载占位文件不等于存在身份材料。
- 受控的进程重启/容器替换、release/wake 后身份不变。恢复 CP 前确认已迁移实例均满足挂载与 immutable Secret 校验。

若导入或切换失败，保持 CP 停止、保留原文件与 Secret，不覆盖任何一份。旧副本尚未清理时可恢复原模板继续旧形态，但仍是未解决的 PVC 凭据缺口。清理后回退应用版本必须保留有效 Secret 挂载，不能反向导出私钥到 PVC；先在维护环境验证旧版本兼容。缺失 Secret 只能恢复已知原身份，不能“删 Secret 后重试”来生成新身份。

## 证据边界

身份实现的 Go/client-go fake 和本地 Linux worker 镜像记录覆盖原生配对格式、只读挂载、失效/缺失/陌生 Secret、重启和普通状态保留。它们不证明真实 K8s Secret 投影、CSI/PVC 恢复或现网迁移。没有当前现场证据时，不能认定旧 PVC 私钥副本已清理。

现场验收需分别记录原公钥/身份保持、Secret 挂载、旧副本清理与 release/wake 结果；只记录非敏感结果，不导出私钥。
