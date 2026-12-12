# control-plane 生产镜像验收

> **历史基线快照（`81e8989`）**：文末测量对应 `#211` 阶段镜像（早于固定 `gh` 交付），仅作验收方法与历史基线留档，不代表当前版本已通过集群验收。

生产 CP 镜像提供静态 Go 控制面、系统 CA、内嵌控制台和固定 gh 2.97.0，采用非 root distroless，worker 运维仅使用 TCP。不提供 Node、npm、worker TS runtime 或 shell；本地 CP 的 HTTP/DB 开发无需 Node 或 TS runtime 构建，不支持 CP 本地 stdio 执行端。GitHub 临时材料和验收边界见[装配与外部集成运维](../operations/assembly-and-integrations.md#github-网页授权与-worker-供给)。

## 当前验收方法

- 以最终构建镜像运行 `CONTROL_PLANE_TEST_IMAGE=<本地镜像> go test ./deploy/platform -run TestControlPlaneImage -v`，核对静态入口、非 root、CA、gh 固定版本、实际 tmpfs 校验及 SQLite 启动/重启。distroless 不使用 `docker exec sh` 验证。
- 无挂载和独立数据卷两种场景分别检查 SQLite/WAL/SHM 所有权与完整性；镜像测试只连接本地 fixture，不是集群验收。
- 在获准发布窗口核对 GitOps 与实际 Pod 的 imageID、安全上下文、PVC、ServiceAccount、Recreate 和单写者；分别验证 `/healthz`、`/readyz`、认证 IPC、实际授权与原生交互。
- 发布遵循 merge → main CI → 不可复用 tag → release-retag → 外部 GitOps 仓库 bump → Flux；镜像回退不删除 PVC，schema/Secret 兼容性单独确认。不切到宿主 CP。

## 有限测量证据

基线 `81e8989`、本地镜像 `agent-platform/control-plane:issue-211` 的 no-push 构建及最终镜像测试通过：静态 ELF、UID/GID、CA、无 Node/runtime，以及无挂载和 named volume 下 SQLite/WAL/SHM 归属 1000、启动、重启和 integrity check。该镜像尚不包含当前 GitHub gh 交付，不能证明当前镜像的 gh/tmpfs 边界。

同一基线的 Go build/vet/test、Linux race、web 生成与构建、TS IPC 测试有通过记录。Windows race 执行报 `0xc0000139`，不计通过。生产 rollout、真实 PVC 和 worker IPC 未执行；本地 named volume、probe 或 TCP socket 测试不能代替这些证据。
