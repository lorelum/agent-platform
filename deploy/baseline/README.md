# 常驻 worker 与部署基线

静态期望态（namespace、CP、router、Ingress、网关及其镜像 pin）归 infra-gitops `apps/prod/agents/`，由 Flux 调谐。worker Deployment、Service、ConfigMap、角色 PVC 和专属 Secret 由控制面管理。本目录只提供密钥引导、配置参照与验证脚本；设计依据见 [ADR 0016](../../docs/adr/0016-static-plane-into-gitops.md)。

## 拓扑与资产

私有客户端 → CoreDNS rewrite → 私有 Traefik `websecureinternal` → `*.agent.internal.lorelum.com` IngressRoute → worker-router → CP vhost → worker Service :6767 → Paseo 原生 agent。路由依赖 kube-dns，不维护第二份路由表。模型调用经 `gateway:8080`，平台模型凭据由 Secret 提供，不写普通卷。

常驻交付由 `resident-worker` 公共基座和独立 `codex-assets` / `omp-assets` 组成。普通 init 导出固定程序资产到 emptyDir，主容器通过 `resident-start` 启动 Paseo 与运维 IPC。程序卷不属于持久数据；CP 不提供聊天或会话恢复。实际数据与凭据保留范围见[常驻数据保留](../../docs/acceptance/resident-data-retention.md)。

| 路径 | 用途 |
| --- | --- |
| `../../workers/resident/` | 公共基座、supervisor、启动入口、gh/Git helper 与组合冒烟 |
| `../../agents/{codex,omp}/resident/` | 原生 agent 固定程序与资产导出 |
| `../platform/Dockerfile.control-plane` | 非 root distroless CP，静态 Go、控制台与固定 gh；worker TCP，无 Node 或 shell |
| `../platform/Dockerfile.llm-gateway-v2` | Go 网关镜像 |
| `config/` | 原生默认配置参照；Codex 对源为 `internal/native/codex/defaults/` embed 副本 |
| `manifests/*.example`、`../platform/*.example` | 无真实值的业务 Secret 模板 |
| `scripts/bootstrap-secrets.sh` | 逐对象逐键检查；仅 `--fix` 写入 |
| `scripts/verify.sh` | 基础设施冒烟，不替代真实客户端或模型调用 |

## 部署（RKE2 core-01）

1. 私有镜像凭据由 infra-gitops 分发到 `agents`、`agent-admission`、`agent-executions` 的 `ghcr-pull`，由 ServiceAccount 引用。部署/恢复前确认有效凭据，不只检查占位对象；见 [GHCR 凭据指引](https://github.com/lorelum/infra-gitops/blob/main/docs/ghcr-pull-credential.md)。
2. 在 `deploy/baseline` 运行 `./scripts/bootstrap-secrets.sh` 检查业务 Secret；仅在获准写入时加 `--fix`。真实值不入 Git、日志或普通文件，轮换走受限的集群 Secret 操作。网关键由 watch 热载，其他键按对应服务的重启要求处理。
3. 在 infra-gitops 恢复/更新静态期望态，确认 namespace、RBAC、PVC、Service 与证书就位，再运行 `./scripts/verify.sh`。不要在本仓寻找静态 manifest 或手工 apply 替代 Flux。
4. 客户端地址为 `ctr-<hex12>.agent.internal.lorelum.com`；配对使用 `happy-secrets` 的 `paseo-password`。名称保留不意味着运行 happy 服务。

通配证书 `agents-agent-internal-tls` 由 cert-manager 提供，应为 READY=True。真实客户端须验证随机子域到预期 Traefik 404 及目标 worker 连接，不能仅用集群内探针证明私有客户端链路。

## 发布与环境更新

发布 PR → merge → main CI 完成 → 不可复用 baseline tag → release-retag。CP/网关经 infra-gitops bump PR 与 Flux rollout。禁止手工 push 或复用已占用 tag，禁止在产物可拉取前更新期望态。

`develop` 上候选镜像的构建或冒烟输入发生变化时，CI 将通过冒烟的 `bridge-candidate` 镜像推到 `ghcr.io/lorelum/agent-platform/resident-bridge-candidate`。镜像 tag 包含提交 SHA、运行 ID 和运行次数。在隔离集群实测中使用 `publish resident bridge candidate (develop)` 摘要提供的 `@sha256:…` 引用。

常驻必须在基座、Codex/OMP 资产与实际三镜像组合冒烟全部成功后，使用同一发布 run 的完整候选 artifact 原子登记。单个 tag 存在不构成候选，不从 `framework_images` 拼装常驻目标。候选登记不更新旧实例；新建固定候选，旧实例只通过显式完整组合更新切换，受理时仍为 released 的实例保持零副本。Pi execution 映射独立管理。

固定 Agent 集合内的组合更新、幂等重放、拆分组合恢复与故障处理见[运维手册](../../docs/operations/ops-runbook.md)。不支持原地加装 OMP、存量事实采集或一体式维护转换。更新前安排维护窗口，停止使用原生会话；202 仅表示目标受理，不保证进程、会话或投影已采用。

## 数据恢复与回退

CP 使用 replicas=1、Recreate、in-cluster ServiceAccount 和 `/data` PVC，禁止同时启动第二个写者。UID/GID/fsGroup 1000 的卷访问权限由部署保证。本地 CP 的 HTTP/DB 开发无需 Node 或构建 `workers/ops-runtime/dist`；worker 运维只连接实际 worker TCP，不启动本地 TS 子进程。

灾难恢复时先停止 CP 并排除其他写者，使用 SQLite backup API，或停写并完成 WAL checkpoint 后备份。不得只复制活跃主文件。静态对象由 Flux 恢复；目标零副本时恢复数据库及配套资源，核对 PVC/Secret 归属后再启动。原卷丢失失败关闭，不补空卷或重新生成身份冒充恢复。

回退在 infra-gitops revert/bump 到已验证旧 tag，保持 Recreate 和单写者，不切宿主 CP/manual Endpoints。数据库迁移、Secret 与已经写入 worker 的内容须单独评估，不能认为镜像回退会撤销它们。保留原 PVC 与身份，恢复匹配版本的备份；跨集群方法与有限测量证据见[迁移验收](../../docs/acceptance/rke2-migration.md)。

## 配置与运行边界

- Codex 初始 TOML 复制到普通 PVC 文件，已有用户文件不覆盖；重启、Pod 替换和 release/wake 保留。模板修改不广播，文件可写不等于实时生效。
- 平台 catalog 默认路径为 `/etc/codex-config/model-catalog.json`。用户改用其他路径后，Profile 激活不保证原生采用；文件、目录、逐会话 Reload 与实际推理分别取证。
- OMP 平台配置只读投影，普通状态选择性保留。模型 key/header 不入普通 PVC；用户原生登录写入 `agent.db` 的凭据是明确例外，备份按敏感数据管理。
- Codex 内层沙箱需要当前模板的 seccomp/AppArmor、用户命名空间及 procMount 设置；不得把这些设置误称为特权容器或随意放宽。执行写操作应显式选择相应沙箱权限。
- Paseo hostname 首启固化，普通 reconcile 不重写用户配置。复制普通状态不能替代身份/配对迁移；身份 Secret 缺失、冲突或非法时停止，不生成新身份兜底。
- GitHub 网页授权、Secret 唯一持久化、存量迁移及无损回退限制见[GitHub 运维](../../docs/operations/ops-runbook.md#github-网页授权与-worker-供给)。

版本与 digest 以 Dockerfile、各镜像目录的 `package.json`/lock 和成功发布 artifact 为准，不在本页重复维护版本表。本地组合冒烟不能替代生产配对、实际仓库权限、模型推理或集群恢复验收。
