# AgentPlatform

自托管 Agent 运行平台：在 k3s 集群中以容器运行 codex / pi 等 coding agent，由控制面（control-plane）统一负责生命周期调度、会话交互与任务队列；外部入口经 Cloudflare Tunnel 进入，模型流量经中转站接入。

> 当前状态：仓库骨架 + 可运行基线固化阶段。`deploy/` 是已验证的手工部署基线（见 [deploy/README.md](./deploy/README.md)），控制面实现按模块逐步落地。

## 布局

```
apps/
  control-plane/     控制面服务（src/modules/ 八个模块，对齐架构调研编号 ①③-⑨；② 为非控制面组件）
  web/               Web 控制台（占位）
packages/
  api/               HTTP 契约唯一事实源 openapi.yaml；TS 类型由 gen:api 生成提交
  skillhub/          技能/知识包挂载层（占位）
deploy/              baseline/（已验证手操基线快照）+ platform/（平台自身部署）
```

## 命令

- 安装依赖：`bun install`
- 测试：`bun test`
- 类型检查：`bun run typecheck`
- Lint / 格式化：`bun run lint` / `bun run fmt`
- 契约类型生成：改 `packages/api/openapi.yaml` 后运行 `bun run --filter '@agent-platform/api' gen:api` 并提交生成物（CI 校验漂移）

## 部署

见 [deploy/README.md](./deploy/README.md)。

## 许可

Apache-2.0，见 [LICENSE](./LICENSE)。
