# 运维控制台

React / TypeScript strict / Vite。只访问 control-plane，不提供会话交互。

## 开发

```bash
npm ci
npm run gen:api     # OpenAPI 变更后生成 src/api/types.ts，提交生成物
npm run build       # 类型检查与生产构建，dist 不入库
npm run dev         # :5173，/v1 代理到 localhost:8090
```

本地联调可用 `kubectl -n agents port-forward svc/control-plane 8090:8090`。页面只用同源 `/v1`；登录 token 存 localStorage，勿在共享浏览器保留登录。

## 页面

- 容器：资源、运行组合、运维操作与诊断。
- Agent 配置：`#/agent-config/codex` 与 `#/agent-config/omp`；条目下编辑或注入容器。旧 catalog / omp 页面路径不再提供。
- OMP 只编辑 `config.yml` / `models.yml` 原文，拒绝非法或多文档 YAML；保存不广播。默认脱敏，显式显示/导出凭据只在页面内存/下载文件，不写浏览器持久存储。绑定快照及文件、目录、逐会话结果在注入弹窗查看。
  切换 OMP 注入目标隔离其详情和异步结果，不取消旧目标已发出的操作。
- 网关：三协议默认槽与预置组；Responses 诊断和手动配置折叠展示。每组「探测目录」按所选协议只读模型目录，不激活、不推理；目录成功不是推理/工具兼容保证。

202 只表示受理；OMP/Codex 注入通过有界状态查询区分成功、部分失败和未知，不自动重放。凭据安全、恢复边界与操作步骤统一见[运维手册](../docs/acceptance/ops-runbook.md)，HTTP 契约见 [OpenAPI](../openapi/openapi.yaml)。
