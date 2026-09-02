# AGENTS.md

> AI 编码代理在本仓库的工作规则。人类协作流程见 [README.md](./README.md)。

## 项目

AgentPlatform：自托管 Agent 运行平台（k3s 上以容器运行 codex / pi 等 agent，控制面统一调度）。
Bun + TypeScript monorepo（`apps/*` + `packages/*`）。

## 布局

- `apps/control-plane` — 控制面服务；`src/modules/` 八个模块对应架构调研编号 ①HTTP ③lifecycle ④interaction(含 codex/pi/opencode 适配器子目录) ⑤task-queue ⑥config ⑦k8s ⑧mcp-host ⑨storage（② 为非控制面组件，不在此列）
- `apps/web` — Web 控制台（占位）
- `packages/api` — HTTP 契约唯一事实源 `openapi.yaml`；TS 类型经 `gen:api` 生成并提交，CI 校验漂移
- `packages/skillhub` — 技能/知识包挂载层（占位）
- `deploy/baseline/` — 已固化可复现基线（密钥集群侧 bootstrap/版本全 pin/五脚本；B 验证计划的对象，控制面接管 worker 供给后整体退役）
- `deploy/platform/` — 平台自身的镜像与部署（改基线前先读 deploy/README.md）

## 命令

- 安装：`bun install`
- 测试：`bun test`；类型：`bun run typecheck`；Lint：`bun run lint`；格式化：`bun run fmt`
- 改 `packages/api/openapi.yaml` 后必须重跑 `gen:api` 并提交生成物

## 代码规则

- `strict: true`；禁裸 `any`（无法避免时 `// @ts-expect-error: 原因`）
- typed error，不抛裸字符串；可失败操作显式 signalling，不静默吞错
- 新代码带测试（`bun:test`，`*.test.ts` 与源码同目录）；单元测试 mock 文件系统与网络
- 修 bug 先写复现测试（先失败后通过）

## Git

- 不直接提交 `main`；一律 PR；一个 issue 一个 PR
- Conventional Commits（`feat(control-plane): ...` / `fix(deploy): ...` / `docs: ...`）；PR 链接 issue
- 行为变更（API 契约、部署形态）先开 issue 对齐再实现

## 红线

- **密钥仅存集群 Secret**（密钥出库 #22）：真实密钥由 `deploy/baseline/scripts/bootstrap-secrets.sh` 在集群侧创建、以 live patch 轮换（零 PR）；仓库只留 `*.example` 占位模板，任何明文或密文 Secret 不入库（sops 密文入库的 v1 形态已退役，age 仅用于离线加密备份）。`deploy/baseline/` 下的 `manifests/secrets.yaml`、`users.txt`、`happy-src/` 仍被 .gitignore 拦截兜底
- 不跑任何 publish 类命令（发版走 CI）
- `deploy/` 的既有 manifests 是已验证基线，改动需在 B 验证计划内回归
