# ADR 0028: 网关集群内 HTTP 上游开放 Service DNS、ClusterIP 与 80/3000

- **状态**：Accepted
- **日期**：2026-10-18
- **决策者**：Issue #300 请求方确认
- **关联**：Issue #300、`internal/gateway/snapshot.go`、`cmd/llm-gateway/main.go`、`openapi/gateway.yaml`、infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`
- **取代**：ADR 0015 决策 4；ADR 0004 的 HTTP 上游矩阵（该部分此前已由 ADR 0015 取代）

## 背景

### 问题

ADR 0015 收口后，网关 HTTP 上游只接受域名形态和显式 `:3000`。这满足当时 newapi 的单一回退路径，但集群内其他 Service 常以 80 暴露，且 Service ClusterIP 也是稳定可达地址。继续禁止无端口、`:80` 与 ClusterIP 会让配置面比实际网络能力更窄。

URL 校验与 NetworkPolicy 分别约束配置准入和实际连接，需配套更新；两者不保证每个通过校验的地址都可达，Service 端口映射仍受下述 targetPort 边界限制。

### 约束与决策驱动

- 网关会把真实上游 key 发往 baseURL；任意私网、任意端口或任意路径不能一起放开。
- HTTP 上游仍必须 origin-only，禁止 path/query/fragment/userinfo。
- Calico 按 Service DNAT 后的 targetPort 评估 egress；本次只承诺 targetPort 80/3000。
- 公网 HTTPS 的 443-only、非集群私网拒绝和 IPv4-only 边界保持不变。
- ClusterIP 必须按部署注入的 Service CIDR 判定，不能把任意 RFC1918 地址当作集群内服务。

## 考虑的选项

### 选项 A：维持域名 + 显式 :3000

- 方案：保留 ADR 0015 的 HTTP 矩阵。
- 优点：网络暴露面最小，无需新增配置。
- 缺点 / 风险：集群 Service 的 80/无端口和 ClusterIP 都不可用。
- 迁移与回退：不适用。
- 结论：不满足 Issue #300，否决。

### 选项 B：放开任意私网、任意端口

- 方案：HTTP 允许所有私有 IPv4 和任意端口，NetworkPolicy 对集群目标放开全部端口。
- 优点：配置最简单，几乎所有内部服务都能填。
- 缺点 / 风险：显著扩大 SSRF 与密钥外带面；配置接受集合远大于实际承诺的集群内 HTTP 能力。
- 迁移与回退：需要大幅收窄 NetworkPolicy，回退成本高。
- 结论：安全边界过大，否决。

### 选项 C：按 Service DNS/Service CIDR 与 80/3000 限制准入

- 方案：HTTP 接受 `service.namespace.svc`、`service.namespace.svc.cluster.local`，以及部署注入 Service CIDR 内的 IPv4 ClusterIP；端口只允许 80/3000，无端口与 `:80` 等价并规范化为裸 host。NetworkPolicy 放开所有 namespace 的 targetPort 80/3000。
- 优点：覆盖集群内常规 Service 形态，同时保留 origin-only、私网与端口边界。
- 缺点 / 风险：所有 namespace 的 Pod targetPort 80/3000 成为可达集合；Service 端口映射到其他 targetPort 仍不支持。
- 迁移与回退：部署侧注入 `GATEWAY_CLUSTER_SERVICE_CIDRS` 并同步 NetworkPolicy；回退为恢复旧校验与旧 newapi-only egress 规则。

## 决策

采用选项 C：

1. HTTP 仅接受 Kubernetes Service DNS（`*.svc` 或 `*.svc.cluster.local`）或 `GATEWAY_CLUSTER_SERVICE_CIDRS` 内的 IPv4 ClusterIP。
2. HTTP 端口只允许 80/3000；无端口与 `:80` 等价，统一规范化为裸 host。
3. NetworkPolicy 允许所有 namespace 的 targetPort 80/3000；Service 端口映射到其他 targetPort 不在本次范围。
4. 以下边界不变：origin-only；公网 HTTPS 仅 443；IPv6 拒绝；非集群私网、环回、链路本地 literal 拒绝。
5. Service CIDR 是部署事实，由 `GATEWAY_CLUSTER_SERVICE_CIDRS` 注入；当前集群使用 `10.43.0.0/16`。

## 理由

集群内 Service 的稳定标识是 DNS 名或 Service CIDR 内 ClusterIP，而不是任意私网地址。URL 校验限制名称/IP 与入口端口，NetworkPolicy 限制实际连接的 DNAT 后 targetPort；DNS 名称形态不证明后端身份，CIDR 包含关系也不证明 IP 已分配给 Service。两层约束互补，不代表相等的可达集合。

## 代价 / 风险

### 正向影响

- 集群 Service 可用 DNS 名、ClusterIP、80/3000 和无端口形式配置。
- host 统一为小写并去掉 DNS 尾点；无端口与 `:80` 有统一规范形，组冲突比较对历史非规范地址使用相同规则。
- 公网 HTTPS、origin-only 和 IPv4-only 行为保持稳定。

### 负向影响与接受的风险

- 所有 namespace 中 targetPort 为 80/3000 的 Pod 都进入网关可达集合，内部攻击面比 newapi-only 规则更大。
- 由于 NetworkPolicy 按 DNAT 后端口匹配，Service 的 80/3000 若映射到其他 targetPort 仍不可用。
- Service DNS 形态不构成后端信任证明；误配或不可信后端可能收到真实上游 key 和请求内容，实际连接仍依赖 NetworkPolicy 限制。
- Service CIDR 配置错误会扩大或阻断 ClusterIP 准入；非法 CIDR 必须启动失败。

### 迁移 / 运营影响

- 新网关镜像需要先具备 CIDR 配置与校验，再在 infra-gitops 注入 `GATEWAY_CLUSTER_SERVICE_CIDRS` 并更新 egress NetworkPolicy。
- **破坏性变更 / rollout 门禁**：HTTP 不再接受 Service 短名（例如 `http://newapi.infra-prod:3000`、`http://relay-service:3000`）或自定义域名，即使旧版本可解析并接受。部署新镜像前必须审计所有协议生效槽及预置组 URL，只核对 URL、不输出 key；将短名迁移为 `service.namespace.svc` 或 `service.namespace.svc.cluster.local`，自定义域名确认实际目标后迁移。审计或迁移未完成，不得 rollout；在部署 PR 留存脱敏预检结论。非法生效槽会阻断新镜像启动；非法预置组会被列表过滤并拒绝激活，不一定阻断启动。
- 上游组改名仍原样搬迁 Secret 值，不因历史 URL 非法而新增拒绝条件；合法 URL 的改名响应使用与列表相同的规范形，非法历史 URL 仍返回原有值且不进入有效组列表。
- 部署时核对 Service CIDR 与真实集群配置一致；合法但过宽的 CIDR（例如 `0.0.0.0/0`）会扩大 HTTP IPv4 literal 准入，语法校验不代替部署值审核。
- live 验收分别覆盖 DNS/ClusterIP 的 80/3000、公网 HTTPS 443、非集群私网 HTTP 拒绝，并记录 Service 80 映射到未放行 targetPort 时不可用。
- 回退时恢复旧镜像、旧矩阵和 newapi-only egress 规则；已配置的 ClusterIP/80 上游需要改回域名 + `:3000`。

## 何时重新评估

- 需要支持 targetPort 80/3000 以外的 Service 映射时。
- 需要跨多个 Service CIDR 或集群迁移时。
- 出现非预期私网访问、上游 key 外带或异常 baseURL 审计事件时。
- Kubernetes 引入可稳定表达 FQDN/Service 身份的 egress 策略机制时。

## 证据与关联

- Issue #300：需求、边界与验收。
- `internal/gateway/snapshot.go`：上游矩阵校验与 HTTP 80 规范化。
- `cmd/llm-gateway/main.go`：`GATEWAY_CLUSTER_SERVICE_CIDRS` fail-closed 解析。
- `openapi/gateway.yaml`、`openapi/openapi.yaml`：管理面契约描述。
- infra-gitops `apps/prod/agents/llm-gateway-v2.yaml`：all-namespace targetPort 80/3000 egress 规则。
