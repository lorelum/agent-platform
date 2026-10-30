# 常驻数据保留

常驻环境按数据、凭据和镜像资产分别管理。以下承诺以原 PVC/Secret 仍存在且可访问为前提，不等于备份、灾备或活动任务恢复。责任依据见 [ADR 0025](../adr/0025-resident-data-and-assets.md)。

## 存储与生命周期

| 内容 | 存储与写入方式 | 保留边界 |
| --- | --- | --- |
| 用户工作区 | `/workspace`，workspace PVC | 进程重启、容器替换、升级与释放/唤醒复用原卷 |
| Codex 普通配置与历史 | `/root/.codex`，codex PVC；`config.toml` 仅在路径不存在时初始化，保留已有文件与用户链接；旧平台模板链接迁移为普通文件 | 已落盘文件随原卷保留；不随 ConfigMap 模板自动更新 |
| OMP 普通状态 | `omp-state` PVC 挂 `/var/lib/omp-state`；仅链接 agent/history/stats 数据库及其旁文件、sessions、blobs、memories、custom-session-files；用户 `AGENTS.md` 单文件链接到 `instructions/AGENTS.md` | 复用原卷，不整体持久化 `.omp`；用户原生登录写入 `agent.db` 的凭据是明确例外 |
| OMP 平台配置 | ConfigMap `config.yml` + 实例 Secret `models.yml` 合并只读投影到 `/etc/omp-config`，原生路径为链接 | 使用接受时的固定快照；不随共享模板改变，不复制模型 key/header 到普通卷 |
| 命名用户指令 | 平台 SQLite 保存当前配置和已接受首次内容；Codex `AGENTS.md` 在既有 codex-home，OMP 在 omp-state 的受限 instructions 目录 | 保存/删除不下发；恢复/release-wake不读取当前库重铺，保留本地修改；显式清除只移除对应用户文件，空文件不是删除 |
| Paseo 普通配置与状态 | `/root/.paseo`，paseo PVC；模板存在且 `config.json` 不是普通文件时复制；已有普通文件保留 | 已落盘文件随原卷保留；不承诺终端、进程或任务自动恢复 |
| Paseo 身份 | 每实例独立 immutable Secret，只读挂载到 `/root/.paseo/daemon-keypair.json` | 重启、升级及释放/唤醒复用；缺失或损坏时拒绝操作，不生成新身份冒充恢复 |
| 平台 IPC token | `<id>-ipc` Secret，投影到 `/etc/ipc/token` | 释放时撤销，唤醒时重新确保；与原生身份独立 |
| 外部凭据 | 集群 Secret；Codex 平台默认模型 key 由 gateway 持有，OMP 直连模型 key/header 由模板及独立实例 Secret 持有 | 不复制到普通 PVC；env 注入不提供热更新 |
| 平台必需 agent、工具与依赖 | 镜像及依赖锁；主要位于 `/opt/worker-deps`、`/opt/agent-runtime` | 替换容器后由所选镜像提供，不依赖运行期手装 |
| 用户手装工具与临时配置 | 持久挂载之外的容器可写层 | Pod 内进程重启不会替换容器；容器替换、升级及释放/唤醒不保证保留 |

普通配置或历史目录不代表允许存放平台密钥。平台默认 Codex gateway 配置不要求原生登录；模型 key/header 不得写入工作区或普通 PVC。OMP 用户在原生界面自行登录而写入 `agent.db` 的凭据是本次明确接受的例外，备份须按敏感数据管理；不扩大到平台注入的模型凭据。各 agent 按实际原生路径确定保留范围，不整体挂载 `.omp`。

## 操作边界

- Catalog「应用并重载」更新 ConfigMap，确认文件 hash 后刷新目标 daemon 的 Codex 目录并逐项原生 reload 顶层会话；共享 Paseo 和 Pod 不重启，不覆盖已有普通用户配置。会中断 turn，不自动换模或续跑。操作期间不要并发创建、删除、归档；复查不保证原子消除竞争。文件/目录/逐项结果分别显示，部分失败与未知不自动重建。升级、回退及证据边界见 [ADR 0030](../adr/0030-targeted-codex-catalog-reload.md)。
- OMP「应用并重载」固定所选模板版本，更新实例 ConfigMap/Secret，确认双文件 hash 后仅刷新本 daemon 的 OMP provider/cwd 与目标顶层会话。与 Codex 相同，不重启共享 Paseo/Pod、不排队、不自动换模或续跑；文件/目录确认不代表推理成功。模板保存不广播，恢复不读取当前模板，缺失/损坏的实例 Secret 失败关闭。
- 控制台“重启（滚动重建）”、镜像升级和释放/唤醒可能替换容器，与 Pod 内进程重启不同。替换前自行保存需要保留的普通数据，不把凭据导出到普通 PVC。
- 释放保留数据卷和 Paseo 身份；唤醒校验并复用保留资源，缺失或归属冲突明确失败，不创建空卷冒充恢复。
- Purge 删除实例的 owned 资源，包括数据 PVC、身份 Secret、实例 OMP Secret，不删除共享 OMP 模板及其凭据 Secret。被实例引用的模板不可删除。

上述为实现边界，不是生产集群恢复验收记录；文件保留也不证明原生客户端配对或中断任务可以自动续接。
