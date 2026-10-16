# Paseo 身份 Secret 与存量迁移（#285）

> 迁移工具已退役：`deploy/tools/import-paseo-identity.py` 在全部存量实例迁移完成后删除。下文命令保留为执行记录，不再可直接运行；若未来出现极老存量实例需手工迁移，用`git log --diff-filter=D -- deploy/tools/import-paseo-identity.py` 找到删除提交，从历史取回脚本。

## 当前实现与边界

新建常驻实例在任何 PVC/Deployment 创建前，生成 Paseo 0.7.2 v2 X25519 身份并保存到 `<container-id>-paseo-identity`（Opaque、immutable）Secret。`daemon-keypair.json` 以只读 `subPath` 文件挂到 `/root/.paseo/daemon-keypair.json`，静态 `PASEO_HOME=/root/.paseo` 绑定实际读取位置；普通 Paseo 状态仍用原 PVC。平台验证版本、编码、密钥长度及公私钥配对，不记录内容。

专属 Secret 的 managed-by/container-id/framework/worker 标签沿用资源归属；采用接管名称时 worker 标签是实际 Deployment 名，不改变原 PVC/对象名。不与可释放的 IPC token 共用 Secret，不存入 SQLite、ConfigMap 或配置快照。Release 保留身份；wake、reconcile、restart 只读校验，缺失/冲突/非法停止，不重新生成。Purge 两阶段归属核查后同时删除身份 Secret。

immutable 防止已校验材料被原地改写；subPath 不依赖热更新。worker 在每次启动 Paseo 前只读校验实际输入，非法即退出，避免原生解析失败后的临时重生写入；通过后 `exec` 官方 supervisor 入口，PID 托管与停止语义不变。身份更换是显式维护，不是配置激活的一部分。仍不启用 relay/Hub/SSH，不改 Paseo 安装包，不增加后台凭据同步或新服务。

**旧实例不会被自动迁移。** 常规 reconcile/restart/wake 遇到缺失身份挂载会拒绝，而不是补挂载并滚动 Pod。ConfigMap-only catalog 更新继续可用，且不写 Pod 模板。身份挂载成功只遮住原文件，不等于旧 PVC 中的副本被删除。

## 迁移前提

以下仅供管理员在批准的维护窗口执行，本次实现未操作生产。先冻结管理写并停止 CP 写者（通过既有 infra-gitops 维护流程），避免与资源协调竞争；保留旧 worker 运行供导入读取。替换 Pod 会中断交互，非 PVC 的工具/配置可能丢失，事先告知使用者。不要因配置生效失败自动进入本流程。

确认目标实例/namespace/Deployment/PVC 归属，使用当前锁定且可拉取的 worker 镜像。不要备份凭据到普通磁盘、终端记录或工单；不要开 shell tracing、kubectl debug 日志，或输出 Secret YAML。集群 Secret 的访问、存储加密和备份权限仍须由管理员治理，Secret 本身不等同于绝对安全。

### 1. 导入，不改变运行中的 Pod

在仓库根使用具备目标 namespace 权限的管理环境：

```sh
python3 deploy/tools/import-paseo-identity.py \
  --namespace "$NS" --deployment "$WORKER" --container-id "$CONTAINER_ID"
```

工具校验 Deployment/源 Pod 标签，在唯一 owned Running Pod 中使用锁定镜像自带的原生密码学库校验普通身份文件，经内存捕获后创建 immutable Secret。已存在则核对归属、immutable 和原字节一致；不覆盖、不轮换，不把值放命令参数、临时文件或输出。源文件缺失/符号链接/损坏、已有 Secret 不一致时停止，先定位事实，不生成新身份兜底。没有 Running Pod 的旧实例需要先用批准的离线维护方式读取原 PVC，不应调用新建接口代替迁移。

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
- 原有客户端直连及原生模型列表可用，IPC 注册正常；catalog 激活仍只重启进程且失败不替换 Pod。
- 在没有 Secret 文件覆盖的维护视图中，旧 PVC 不再含私钥副本；存在空挂载占位文件不等于存在身份材料。
- 受控的进程重启/容器替换、release/wake 后身份不变。恢复 CP 前确认已迁移实例均满足挂载与 immutable Secret 校验。

若导入或切换失败，保持 CP 停止、保留原文件与 Secret，不覆盖任何一份。旧副本尚未清理时可恢复原模板继续旧形态，但仍是未解决的 PVC 凭据缺口。清理后回退应用版本必须保留有效 Secret 挂载，不能反向导出私钥到 PVC；先在维护环境验证旧版本兼容。缺失 Secret 只能恢复已知原身份，不能“删 Secret 后重试”来生成新身份。

## 已执行的验证与未验证项

- Go/client-go fake：生成与原生配对格式、供给幂等、失效/缺失/陌生 Secret、只读挂载漂移、保留资源唤醒、显式重启、镜像协调、释放/真删除归属及 legacy config-only 非破坏性更新。
- 原版本地 Linux worker 镜像：Go 生成/原生生成的身份读取、嵌套只读文件挂载、显式旧副本一致性清理、进程重启和两次容器运行、普通状态与 server-id 保留。
- 导入工具：命令边界/冲突处理测试；镜像内真实原生读取探针验证有效、缺失和不配对身份。
- **未完成真实 K8s Secret 投影、CSI/PVC 恢复及现网迁移验收。** Docker 挂载和 client-go fake 不是这些项目的替代证据。#285 的代码交付不表示生产旧副本已清理。

本地镜像验证：

```sh
PASEO_IDENTITY_TEST_IMAGE=agent-platform/codex-worker:ci \
  go test -v ./internal/paseo -run '^TestIdentityImage$' -count=1
PASEO_IDENTITY_TEST_IMAGE=agent-platform/codex-worker:ci \
  python3 -B -m unittest discover -s deploy/tools -p '*_test.py' -v
```
