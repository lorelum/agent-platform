# ADR 0021: 三协议槽与临时执行授权

- **状态**：Proposed

## 协议与入口

固定 Responses、Chat Completions、Messages 三协议，各有一个默认槽，共用不可变快照/generation；三槽可为空，未配置返回 503。常驻与临时入口的完整协议服务见 [ADR 0022](./0022-client-neutral-gateway.md)。组标识全局共享，可重复凭据；activeAlias 在各槽独立按唯一匹配判定。

`:8082` 只提供三协议 POST，不提供模型目录。执行 namespace 的网络策略只允许网关执行入口和 DNS，不能访问常驻入口、管理面或直连上游绕过授权。DNS 隧道残余风险见 [ADR 0020](./0020-pi-ephemeral-execution.md)。

## 逐请求授权

令牌按摘要查内存登记，校验未撤销/未到期、协议、请求体模型、请求数和并发上限；任一失败不触达上游。受理即计数，上游失败也算，响应结束释放并发。单体最多 32 MiB，另有全局在途缓冲上限，超限 503。不把请求数当金额或输出 token 预算。

管理面 PUT 登记同内容幂等、冲突拒绝，DELETE 撤销幂等。已撤销的登记不能再登记；未知 ID 撤销不创建状态，CP 不得对已撤销 execution 再 PUT。登记仅内存，不写 Secret，不进入配置 persist-first 范围。

网关每次启动生成 instanceId，管理响应头提供 `X-Gateway-Instance-Id`。CP 从配置响应检查实例变化，标记在途执行 authorization_lost 并停止 Pod，不重签、不重跑。单副本 Recreate 避免请求分到不同内存登记的 Pod。

## 理由与风险

不透明令牌配合内存额度使重启后旧授权失效；签名令牌若计数丢失却仍有效会恢复额度。代价是网关发布会中断常驻服务并导致在途执行失败。任务可读令牌并在额度内任意消费，网关失守等于上游 key 泄露。

协议配置写仍遵循 [ADR 0019](./0019-gateway-persist-first.md)，每协议使用独立路径，不静默写 Responses 槽。HTTP 细节以 `contracts/http/gateway.yaml` 为准。本文状态不表示部署网络策略或真实上游已验收。
