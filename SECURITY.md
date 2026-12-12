# 安全策略

## 报告安全漏洞

如果发现安全问题、凭据泄露风险或权限隔离绕过，**请不要直接提交公开 Issue**。请通过仓库的 GitHub Security Advisories（Security → Advisories → Report a vulnerability）私下提交，并尽量附带影响范围、复现步骤及观察到的结果。

## 安全与隔离边界

部署和使用 AgentPlatform 前请确认以下平台边界：

- **同环境多 Agent 共享边界**：同一个常驻环境 Pod 内的 Codex、OMP、运维 runtime 与工作区共享容器和 UID，彼此之间**不构成强安全沙箱隔离**。不要将不受信任的多方工作负载放入同一个环境。
- **第三方工具与插件权限**：通过 MCP、Plugin 或自定义工具运行的代码均在 Worker 容器用户权限下执行，平台不提供额外的第三方代码认证或强沙箱保证。
- **凭据持久化边界**：模型上游 Key、OAuth 凭据、MCP/Lark 敏感配置等真实密钥仅存放在 Kubernetes Secret 中，不进入 Git 仓库、SQLite 普通表、API 响应或日志。开启原生工具登录写入 PVC（如 OMP `agent.db` 或 Lark 专用认证目录）时，对应卷备份必须按敏感数据管控。
- **网络暴露边界**：控制面、网关管理面（`:8081`）、Worker 运维 IPC（`:4600`）与 Worker Bridge（`:4601`/`:4602`）均面向集群内或受控私网，不得直接暴露到公网。
