# 常驻 Worker 与部署基线

静态期望态（Namespace、RBAC、CP、`paseo-central`、Ingress/通配证书、网关及其镜像 pin）由部署方通过外部 GitOps 仓库（如 Flux）或独立 Kubernetes 清单管理。Worker Deployment、Service、ConfigMap、角色 PVC 与专属 Secret 由控制面管理。本目录提供配置参照、Secret 模板与基础设施验证脚本；设计依据见 [ADR 0016](../../docs/adr/0016-static-plane-into-gitops.md)。

## 拓扑与资产

私有客户端通过 `*.<worker-base-domain>`（例如 `*.agent.example.internal`）的 Traefik 通配入口连接 `paseo-central:6767`。Central 向 CP 验证准入，再通过 mTLS 连接目标 Worker 的 `4601` 执行通道（启用终端能力时含 `4602`）。模型调用由 Worker 经 `gateway:8080` 发出。

`resident-worker` 提供 Worker Bridge 和运维 IPC。`codex-assets` 由 init 容器导出到 `emptyDir`；`omp-assets` 新实例通过 Kubernetes `image` 卷只读挂载（`subPath: opt/agent-assets/omp`）。工作区与原生状态的持久化范围见[常驻环境数据保留边界](../../docs/operations/resident-and-paseo.md#常驻环境数据保留边界)。

| 路径 | 用途 |
| --- | --- |
| `../../workers/resident/` | 公共基座、supervisor、启动入口、gh/Git helper 与组合冒烟（详见[常驻镜像说明](../../workers/resident/README.md)） |
| `../../agents/{codex,omp}/resident/` | 原生 agent 固定程序、依赖锁与资产导出 |
| `../platform/Dockerfile.control-plane` | 非 root distroless CP，静态 Go、控制台与固定 gh；worker TCP，无 Node 或 shell |
| `../platform/Dockerfile.llm-gateway-v2` | Go 网关镜像 |
| `config/` | 原生默认配置参照；Codex 对源为 `internal/controlplane/native/codex/defaults/` embed 副本（同目录下的 `paseo-config.json` 为历史独立 daemon 兼容遗留模板） |
| `manifests/*.example`、`../platform/*.example` | 无真实值的业务 Secret 模板（`manifests/secrets.yaml.example` 属早期遗留模板，现行控制面与网关请以 `../platform/*.example` 及 Central/Bridge mTLS Secret 清单为准） |
| `scripts/bootstrap-secrets.sh` | 早期遗留的逐键检查脚本（仅 `--fix` 写入；未覆盖 `control-plane-secrets` 与 Central/Bridge mTLS Secret） |
| `scripts/verify.sh` | 基础设施冒烟，不替代真实客户端或模型调用 |

## 集群部署前置与核验

1. **私有镜像拉取凭据**：在 `agents`、`agent-admission`、`agent-executions` 命名空间提前配置有效的 `ghcr-pull`（或对应私有镜像仓库的 `imagePullSecret`）并由 ServiceAccount 引用。部署或恢复前确认凭据实际可拉取，不只检查占位对象。
2. **业务与 mTLS Secret**：按 `../platform/*.example` 及 [Central Paseo 准入和 Worker 证书](../../docs/operations/resident-and-paseo.md#central-paseo-准入和-worker-证书) 在集群中准备 `control-plane-secrets`、网关密钥、以及 5 组 Central/Bridge mTLS Secret（`paseo-cp-admission`、`paseo-central-admission`、`paseo-worker-ca`、`paseo-worker-probe`、`paseo-central-bridge`）。真实密钥值不入 Git、日志或普通文件，轮换走受限集群 Secret 操作。网关密钥由 watch 热载，其余按对应服务的重启要求处理。
3. **恢复/应用静态期望态**：在部署方的外部 GitOps 仓库（或静态 K8s 清单）中确认 Namespace、RBAC、PVC、Service、Ingress、证书与静态 Deployment 就位，再运行 `./scripts/verify.sh`。不要在本仓寻找生产静态 manifest 或手工 apply 替代 GitOps。
4. **客户端接入地址**：实例地址形如 `ctr-<hex12>.<worker-base-domain>`（例如 `ctr-<hex12>.agent.example.internal`）。AP 环境详情提供该实例的独立连接密码。

通配证书（如 `agents-agent-internal-tls`）由 cert-manager 自动签发并应处于 `READY=True`。真实客户端须验证随机子域返回预期 Traefik 404 及目标 Worker 正常连接，不能仅用集群内探针证明客户端链路。

## 发布与环境更新

发布提交先合入 `main` 并等待 push CI 产出不可变的 `sha-<short>` 镜像，再为该提交打新的 `baseline-vX.Y` tag 触发 `release-retag`。CP 和网关通过外部 GitOps 仓库 bump 镜像 tag 与 Flux rollout 更新。

`resident-worker:baseline-vX.Y` 交付 Worker Bridge 和运维 runtime。Paseo 由 Central 提供。管理员须使用同一发布 run 产出的完整候选 artifact（`resident-candidate.json`）原子登记。单个 tag 存在不构成候选，不从 `framework_images` 拼装常驻目标。候选登记不更新旧实例；新建固定所选候选，旧实例只通过显式完整组合更新切换，受理时仍为 released 的实例保持零副本。Pi execution 映射独立管理。

固定 Agent 集合内的组合更新、幂等重放、拆分组合恢复与故障处理见[常驻与 Paseo 运维手册](../../docs/operations/resident-and-paseo.md)。不支持原地加装 OMP、存量事实采集或一体式维护转换。更新前安排维护窗口并停止使用原生会话；`202` 仅表示目标受理，不保证进程、会话或投影已采用。

## 数据恢复与回退

CP 使用 `replicas=1`、`Recreate`、in-cluster ServiceAccount 和 `/data` PVC，禁止同时启动第二个写者。UID/GID/fsGroup 1000 的卷访问权限由部署保证。本地 CP 的 HTTP/DB 开发无需 Node 或构建 `workers/ops-runtime/dist`；worker 运维只连接实际 worker TCP，不启动本地 TS 子进程。

灾难恢复时先停止 CP 并排除其他写者，使用 SQLite backup API，或停写并完成 WAL checkpoint 后备份。不得只复制活跃主文件。静态对象由外部 GitOps / 清单恢复；目标零副本时恢复数据库及配套资源，核对 PVC/Secret 归属后再启动。原卷丢失失败关闭，不补空卷或重新生成身份冒充恢复。

回退在外部 GitOps 仓库 revert/bump 到已验证旧 tag，保持 `Recreate` 和单写者。数据库迁移、Secret 与已经写入 worker 的内容须单独评估，不能认为镜像回退会撤销它们（详见[控制面存储升级与恢复](../../docs/operations/storage-upgrades.md)）。保留原 PVC 与身份，恢复匹配版本的备份；跨集群恢复流程参考[迁移记录](../../docs/acceptance/rke2-migration.md)。

## 配置与运行边界

- Codex 初始 TOML 复制到普通 PVC 文件，已有用户文件不覆盖；重启、Pod 替换和 release/wake 保留。模板修改不广播，文件可写不等于实时生效。
- 平台 catalog 默认路径为 `/etc/codex-config/model-catalog.json`。用户改用其他路径后，Profile 激活不保证原生采用；文件、目录、逐会话 Reload 与实际推理分别取证。
- OMP 平台配置只读投影，普通状态选择性保留。模型 key/header 不入普通 PVC；用户原生登录写入 `agent.db` 的凭据是明确例外，备份按敏感数据管理。
- Codex 内层沙箱需要当前模板的 seccomp/AppArmor、用户命名空间及 `procMount` 设置；不得把这些设置误称为特权容器或随意放宽。执行写操作应显式选择相应沙箱权限。
- CP 从实例 ID 派生 Paseo Host 标识。复制普通状态不能替代身份迁移。原身份 Secret 缺失或冲突时，按[常驻与 Paseo 运维手册](../../docs/operations/resident-and-paseo.md)恢复并验证。
- GitHub 网页授权、Secret 唯一持久化、存量迁移及无损回退限制见[装配与外部集成运维](../../docs/operations/assembly-and-integrations.md#github-网页授权与-worker-供给)。

版本与 digest 以 Dockerfile、各镜像目录的 `package.json`/lock 和成功发布 artifact 为准，不在本页重复维护版本表。本地组合冒烟不能替代生产配对、实际仓库权限、模型推理或集群恢复验收。
