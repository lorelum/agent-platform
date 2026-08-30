# Happy Coder + Codex 基线部署（k3s）

> 本目录是已验证的手工部署基线：manifests 为当前集群实际运行的快照，改动需配合验证计划回归后再合入。

## 架构

```text
手机 App ──► Cloudflare Tunnel ──► happy-server:3005(中继/同步)
                                       │ WebSocket(E2E加密)
                                       └──► codex-worker-{N}  (happy codex)
                                                │
                                                └──► new-api 中转站 /v1/responses
                                                         │
                                                         └──► 上游模型 (glm/deepseek/gpt...)
```

## 关键事实（已从源码核实）

- happy 是 codex 的 CLI 包装器，happy codex 把会话加密同步到 happy-server
- happy-server 是 WebSocket 加密中继（端口 3005），需要 HANDY_MASTER_SECRET
- happy-cli 通过环境变量 HAPPY_SERVER_URL 指向自建中继（默认官方 api.cluster-fluster.com）
- codex CLI 的 wire_api 只支持 responses；new-api 收到 /v1/responses 后自动转成上游 chat.completions —— 所以 codex 直接连 new-api 即可，无需适配层
- 用 new-api 时不要 codex login（那是发给 api.openai.com 的），用 env_key + config.toml 指向 new-api base_url 即可
- cc-switch 的"本地路由"是本地起一个转换代理（responses↔chat/anthropic 互转）；但 new-api 已内置这个转换（relay/channel/openai/chat_via_responses.go），所以本方案不需要 cc-switch 那套本地路由，codex 直接指向 new-api 即可

## 目录结构

| 文件 | 说明 |
| --- | --- |
| `Dockerfile.happy-server` | happy-server 镜像（官方单容器版） |
| `Dockerfile.codex-worker` | codex 工作镜像（node + codex + happy） |
| `scripts/build-images.sh` | 构建两个基线镜像并 push 到私有 registry |
| `scripts/apply.sh` | 按顺序应用 manifests |
| `manifests/happy-server.yaml` | happy-server: Deployment + Service + PVC |
| `manifests/cloudflared.yaml` | 隧道客户端 Deployment |
| `manifests/secrets.yaml.example` | Secret 模板（真实 secrets.yaml 不入库，gitignore 拦截） |
| `manifests/codex-worker.yaml` | 1 个测试 worker（指向 new-api） |
| `manifests/codex-worker-5x.yaml` | 批量 5 个 worker |
| `users.txt.example` | 5 个用户清单模板（真实 users.txt 不入库） |

## 一、前置

- 一台装有 k3s 的服务器（公网 IP，SSH 可访问）
- 一个域名托管在 Cloudflare（做隧道）
- new-api 中转站（公网可访问），有 OpenAI 协议通道的模型（glm/deepseek/gpt）
- 服务器上装有: docker / kubectl / k3s

## 二、测试阶段（只验证"能不能连"，先建 1 个 worker）

> 测试阶段只需要 4 个文件：`Dockerfile.happy-server` / `Dockerfile.codex-worker` / `manifests/happy-server.yaml` / `manifests/secrets.yaml`（cloudflared / 5x / apply.sh / users.txt 是后续 5 人阶段用）

1. 上传并构建镜像：

   ```bash
   rsync -av AgentPlatform/deploy/baseline/ user@server:/opt/agent-baseline/
   cd /opt/agent-baseline
   REGISTRY=你的registry ./scripts/build-images.sh   # 或 vi 脚本里改 REGISTRY
   ```

2. 填 secrets（三个值，模板即结构）：

   ```bash
   cp manifests/secrets.yaml.example manifests/secrets.yaml
   vi manifests/secrets.yaml
   ```

   - `master-secret`: `openssl rand -hex 32`
   - `openai-api-key`: new-api 的 key
   - `tunnel-token`: 先留空（测试可用 port-forward 代替）

   ⚠️ secrets.yaml 是明文密钥，已被 gitignore；任何形式的密钥明文不进 git

3. 起中继（先不建隧道，用 port-forward 快速验证）：

   ```bash
   kubectl apply -f manifests/secrets.yaml
   kubectl apply -f manifests/happy-server.yaml
   kubectl get pods -l app=happy-server          # 等 Running/Ready
   kubectl port-forward svc/happy-server 3005:3005
   # 本机浏览器开 http://localhost:3005/health 应返回 200（纯 API 模式）
   ```

4. 改 codex-worker.yaml 里的两个值：

   - `CODEX_BASE_URL`: 你的 new-api 地址，形如 `https://你的newapi.com/v1`
   - `CODEX_MODEL`: 测试模型，如 glm-4.6 / deepseek-chat（用 new-api 里 OpenAI 协议通道的模型）

5. 起 1 个测试 worker：

   ```bash
   kubectl apply -f manifests/codex-worker.yaml
   kubectl logs -l app=codex-worker --tail=50
   # 确认: config.toml 已写入、happy 启动无连接错误
   ```

6. 手机连接验证（核心目标）：

   - 装 Happy App（iOS/Android）或 web app（app.happy.engineering）
   - 首次: 服务器上 happy codex 显示配对 QR/码，App 扫码完成 E2E 配对
   - 之后手机看到 codex 会话，发一条消息，确认能跑通（走 new-api → 上游模型）
   - ✅ 能发消息并收到回复 = 连接验证通过

## 三、正式阶段（验证通过后）

1. 建 Cloudflare Tunnel（控制台 Zero Trust → Networks → Tunnels）
   - 拿 token 填 secrets.yaml 的 tunnel-token
   - public hostname: `happy.yourdomain.com` → `http://happy-server:3005`
2. `kubectl apply -f manifests/cloudflared.yaml`
3. 浏览器访问 `https://happy.yourdomain.com/health` 返回 200
4. 手机 App 用 `https://happy.yourdomain.com` 连接（不再用 port-forward）
5. 扩到 5 个 worker: `./scripts/apply.sh 5x`（或 apply codex-worker-5x.yaml）；`cp users.txt.example users.txt` 并换成 5 个真实用户名

## 四、关键注意

- master-secret 丢了 = 所有配对失效。备份好。
- 每个 worker 独立 PVC：/workspace 工作区、/root/.happy 配对私钥、/root/.codex codex 登录态。PVC 别删。
- 共享一个 new-api key：5 个会话共享配额/计费。
- 模型通道: 用 new-api 里 OpenAI 协议（chat/completions 上游）的模型；Anthropic 协议通道当前 new-api 无法接 codex（源码确认不支持 responses→messages 转换）。
- happy-server 单副本，状态在 PVC；想高可用再加副本+共享存储。
