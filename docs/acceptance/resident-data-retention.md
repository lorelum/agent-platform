# 常驻数据保留与运行资产（#277）

本说明区分**目标责任**与**现有实现**。审计基线为 `b0507f94c6d016f155ff562edb149164d13c6792`（2026-10-16）；未执行集群恢复验收。架构决策见 [ADR 0025](../adr/0025-resident-data-and-assets.md)。临时 execution 输入/产物不在此范围。

## 保留矩阵

以下“保留”均指同一组仍存在、可挂载的 PVC/Secret；不是磁盘损坏、集群丢失或误删后的恢复承诺。进程重启指 Pod 内 Paseo/原生进程重启，不是控制台的“重启（滚动重建）”。原生历史文件存在也不保证中断任务继续运行。

| 数据及责任 | 当前路径 / 机制 | 初始化与写入 | Pod 内进程重启 | 容器替换、镜像升级 | 释放 → 唤醒 |
| --- | --- | --- | --- | --- | --- |
| 用户工作区，用户拥有 | `/workspace`，`<id>-workspace` PVC（20Gi） | 平台不复制工作区模板；agent/用户正常写入 | 文件保留，未落盘数据无保证 | 同卷数据保留 | 释放缩容到 0，唤醒复用同卷 |
| Codex 普通用户配置、原生历史，Codex/用户拥有格式 | `/root/.codex`，`<id>-codex` PVC（1Gi） | `config.toml` 不存在才复制 ConfigMap 模板；**现有脚本会删除任意同名符号链接**，见 #284；原生进程自行写历史 | 已落盘文件保留；不承诺原生进程自动恢复会话 | 同卷保留，但启动脚本会再次运行，有上述链接缺口 | 同卷保留，启动脚本再次运行；不创建空卷冒充恢复 |
| Paseo 普通配置、项目/会话等必要状态，Paseo/用户拥有格式 | `/root/.paseo`，`<id>-paseo` PVC（1Gi） | 平台仅在模板存在且 `config.json` 不是普通文件时复制；既有普通文件保留；其他路径/异常文件类型尚未证明不覆盖 | 已落盘状态保留，不等于所有活动服务/终端恢复 | 同卷保留；实际配对可用性未作集群验收 | 同卷保留；同样需验证原生读取与配对 |
| Paseo 敏感身份/认证材料，安全边界归平台 | 当前同一 Paseo PVC；锁定版本写 `daemon-keypair.json`，配置还可承载认证字段 | 原生启动无条件加载/生成身份私钥，不因 `--no-relay` 消失；**不满足只存 Secret 的目标**，见 #285 | 当前文件物理保留不代表合规 | 当前同卷保留，但不能承诺已完成安全隔离或身份恢复验收 | 当前同卷保留；不得以自动生成新身份冒充恢复 |
| Codex 原生认证材料，安全边界归平台 | 原生登录可能写 `/root/.codex` 下认证文件；当前整目录是普通 PVC | 默认 gateway 模板 `requires_openai_auth=false`、无 `env_key`，不要求原生登录；没有证明其他原生登录路径不落 PVC | 不作合规保留保证 | 存在潜在混存风险，纳入 #285 | 同左；gh 单独归 #233 |
| 平台 IPC token、引用的外部凭据 | owned `<id>-ipc` Secret → `/etc/ipc/token` 只读目录投影；其他 `SecretRefs` → env | IPC 握手读取文件；Secret env 不是热更新机制；上游模型 key 由 gateway Secret 持有 | 已投影材料仍可读，env 保持原进程值 | 按 Secret 重注入，不复制至普通 PVC | Resume 检查保留资源；IPC Secret 缺失可由平台重新确保，不代表原生身份可重新生成 |
| 平台必需 agent/工具/依赖，镜像拥有 | `/opt/worker-deps`、`/opt/agent-runtime`、系统工具 | Dockerfile + `worker-package*.json`、ops-runtime 锁文件构建；容器启动不安装平台必需工具 | 仍在同容器 | 来自所选镜像，不保证用户对这些路径的修改 | 来自期望镜像 |
| 用户手装工具/临时配置，可写层由用户承担 | 上述持久挂载之外，例如 `/usr/local`、HOME 其他目录、`/tmp` | 平台日常配置操作不得清除；不承诺镜像之外的可复现性 | 同容器内通常仍在，原生进程自身清理不在保留承诺内 | **不保证保留**，即使 Pod 名不变，容器替换也可能丢失 | **不保证保留**：释放已停止并删除 Pod，唤醒是新容器 |

默认容量取自 renderer/PVC 模板，不代表备份或容量自动扩展能力。用户也不得把 token/key 放入工作区或普通配置；分类以内容而不是目录名为准。历史/日志可能包含敏感内容，不能凭“历史目录”就认定无凭据。

## 运维边界

- Catalog 激活只更新 owned ConfigMap，在 Pod 内重启 Paseo 并检查模型列表；失败/未知不自动重建（#275）。它不会把 ConfigMap 的 `config.toml` 更新复制到已有用户普通配置，目录投影更新和用户配置更新不是一回事。
- 控制台“重启（滚动重建）”会替换 Pod；当前确认框已提示会话中断及非 PVC 工具/配置可能丢失。手动调用 restart API 的操作者也须先告知使用者。镜像更新同样可能替换 running worker，不要把它当作无损进程重启。
- Release 是停算力而非保留整个容器；wake 仅恢复已保留且归属正确的对象，不补建缺失数据卷。缺失/冲突应停止恢复并报告，不能用空目录宣称数据已恢复。
- Purge 不属于本表保留路径：删除 Deployment、Service、ConfigMap、三块 PVC 和 owned IPC Secret；最终 PV 数据处置取决于存储策略，不构成可恢复保证。不得把 purge 当作配置修复手段。
- 不为目录整理迁移既有 Codex PVC，不挂载整个 HOME/rootfs。其他 agent 按实际原生状态决定挂载，不强制三块卷。
- 同一 agent 的 resident 与 execution 镜像/依赖可独立构建选版；不因此新增镜像映射字段、兼容矩阵或自动下载器。

## 已确认缺口与后续验收

1. [#284](https://github.com/lorelum/agent-platform/issues/284)：初始化误删除用户 Codex 配置链接。最小范围是缩窄旧平台迁移识别并保留用户文件/链接，不改资源身份。Linux 运行实际启动脚本：已有普通文件、有效/悬空用户链接、旧平台链接、首次初始化、重复启动；修复前复现、修复后保留用户入口与内容。
2. [#285](https://github.com/lorelum/agent-platform/issues/285)：Paseo 身份私钥与普通状态混存；Codex 原生认证也没有隔离保证。先确认锁定版本支持的原生配置入口与读写约束，再对齐 Secret 真源和存量迁移方案，不能在本对齐文档内假定实现已选定。镜像与集群分别验证普通数据保留、身份/配对连续性、敏感材料不再新增落普通 PVC，失败不重新生成身份或自动重建。

这两个 issue 未完成前，#277 的文档完成不代表初始化与凭据治理缺口已修复。gh 连续性沿用 [#233](https://github.com/lorelum/agent-platform/issues/233)，不重复立项。

## 证据与验证限制

- 挂载/首次复制：[`deployment.yaml`](../../internal/k8s/templates/deployment.yaml)、[`renderer.go`](../../internal/k8s/renderer.go)；配置来源：[`defaults/`](../../internal/agents/codex/defaults/)。
- 缩容、滚动重建、删除：[`client.go`](../../internal/k8s/client.go)；保留对象唤醒：[`resume.go`](../../internal/k8s/resume.go)；镜像协调：[`reconcile.go`](../../internal/k8s/reconcile.go)。
- 构建资产与进程：[`Dockerfile`](../../agents/codex/resident/Dockerfile)、[`supervisord.conf`](../../agents/codex/resident/supervisord.conf)、[`worker-package-lock.json`](../../agents/codex/resident/worker-package-lock.json)。
- 本地镜像 `agent-platform/codex-worker:ap279-280` 内检查锁定 Paseo 包源码（`@getpaseo/server/dist/server/server/{bootstrap,daemon-keypair,config}.js`）：启动加载 keypair、私钥写入 home、认证配置可从 persisted config 读取。仅检查安装包源码，未读取现网凭据。
- 2026-10-16 提取基线 Deployment 初始化脚本，在上述镜像内用临时路径运行：已有 Codex/Paseo 普通配置保持用户内容；自建 Codex 符号链接被替换成模板，链接目标原内容未删。此复现不证明所有异常类型安全，也不证明 PVC 恢复。
- 未执行真实 K8s 容器替换、release/wake、PVC 丢失故障、实际身份/配对恢复测试。源码所示保留机制不是 live 通过记录；后续需在可控环境记录 PVC 身份、文件校验与原生客户端恢复结果，不能记录密钥值。
