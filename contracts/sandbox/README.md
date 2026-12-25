# AP Sandbox 契约导航（切片 A）

本目录沉淀 [总体设计 #576](https://github.com/lorelum/agent-platform/issues/576) 切片 A（[#577](https://github.com/lorelum/agent-platform/issues/577)）冻结的离线契约真源，配套独立架构决策见 [ADR 0038](../../docs/adr/0038-ephemeral-sandbox-domain.md)（当前状态 `Proposed`）。

## 文件地图

| 文件 | 角色与真源归属 | 主要消费者 |
| --- | --- | --- |
| [daemon/v1/protocol.md](./daemon/v1/protocol.md) | 独立版本化的 **CP ↔ `ap-sandbox-daemon` v1 内部协议**（长期真源） | A2（daemon 启动/mTLS/UID/单活动互斥与原子空闲封锁）、A3（就绪/条件空闲回收/显式停止）、A4（上传与稳定导出）、A5（Exec 同步受理/缺失墓碑/停止/分流日志） |
| [daemon/v1/wire.go](./daemon/v1/wire.go) | CP 与 daemon 共享的纯标准库 v1 编译期 wire 常量、SPIFFE/SNI 校验、错误信封与 A2/A4/A5 端点 DTO 及路径/键/环境校验 | A2–A5（`cmd/ap-sandbox-daemon`、`internal/sandboxdaemon`、CP Kubernetes 适配器） |
| [http/slice-a-staging.md](./http/slice-a-staging.md) | 切片 A **跨端点共享语义与限额索引**（A3、A4、A5 全部公开 HTTP 路径、Schema 与错误码已移交 [control-plane.yaml](../http/control-plane.yaml)） | A3–A6 契约语义索引与公开 HTTP 黑盒验收 |
| [http/slice-a-examples.md](./http/slice-a-examples.md) | 对照 #576 `1A / 2 / 3 / 4 / 5A / 8A` 的**可互通正反例与故障收敛样例**（非重复语义补充） | A2–A6 实现与契约回归验证 |

## 公开 HTTP 移交 OpenAPI 规则（零双份真源）

切片 A1 **不修改**现行公开 [control-plane.yaml](../http/control-plane.yaml)，也不添加未实现的空路由或假 Handler。公开接口随对应实现切片合入时，在同一 PR 完成字段移交与暂存稿清理：

| 切片 | 落地范围 | 合入时必须同步的动作 |
| --- | --- | --- |
| **A3**（[#579](https://github.com/lorelum/agent-platform/issues/579)） | `GET /v1/sandbox/capabilities`、`GET /v1/sandbox/templates[/{name}]`、`POST/GET /v1/sandboxes`、`GET /v1/sandbox/create-keys/{createKey}`、`GET/DELETE /v1/sandboxes/{sandboxId}` | **已移交**至 [control-plane.yaml](../http/control-plane.yaml) 并生成 `web/src/api/types.ts`；[slice-a-staging.md](./http/slice-a-staging.md) 仅保留指向正式 OpenAPI 的链接 |
| **A4**（[#582](https://github.com/lorelum/agent-platform/issues/582)） | `POST /v1/sandboxes/{sandboxId}/uploads`、`GET /v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}`、`POST /v1/sandboxes/{sandboxId}/exports` | **已移交**至 [control-plane.yaml](../http/control-plane.yaml) 并生成 `web/src/api/types.ts`；[slice-a-staging.md](./http/slice-a-staging.md#a4-流式原子上传上传键查回与稳定导出已移交正式-openapi) 仅保留跨端点核验补充并改链 `control-plane.yaml` |
| **A5**（[#583](https://github.com/lorelum/agent-platform/issues/583)） | `POST /v1/sandboxes/{sandboxId}/execs`、`GET /v1/sandboxes/{sandboxId}/execs/{execId}`、`GET /v1/sandboxes/{sandboxId}/exec-keys/{opKey}`、`POST /v1/sandboxes/{sandboxId}/execs/{execId}/kill`、`GET /v1/sandboxes/{sandboxId}/execs/{execId}/logs` | **已移交**至 [control-plane.yaml](../http/control-plane.yaml) 并生成 `web/src/api/types.ts`；[slice-a-staging.md](./http/slice-a-staging.md#a5-exec-同步受理操作键查回有界等待与日志流已移交正式-openapi) 仅保留跨端点恢复语义并改链 `control-plane.yaml` |

切片 A 全部公开 HTTP 端点（A3/A4/A5）均已移交 [control-plane.yaml](../http/control-plane.yaml)；[slice-a-staging.md](./http/slice-a-staging.md) 仅保留不与 OpenAPI 重复的跨端点状态语义、指纹规则与限额总表；[slice-a-examples.md](./http/slice-a-examples.md) 保留正反例与排障/回归对照。

## 变更与兼容纪律

1. 任何路径、头字段、错误码、摘要规则、限额或状态跃迁调整，**先更新本文档与样例并经评审对齐**，再修改 CP 或 daemon 实现。
2. `contracts/sandbox/daemon/v1/` 承载内部协议文档（`protocol.md`）与纯标准库共享 wire 包（`wire.go`），已按 [#578](https://github.com/lorelum/agent-platform/issues/578) 在 `scripts/check-image-inputs.sh` 与 `.github/workflows/ci.yml` 精确放行该子路径；`wire.go` 仅允许依赖 Go 标准库，绝不引入 CP 或 `k8s.io/*` 依赖，也绝不泛放行整个 `contracts/`。
3. 禁止引入不兼容的在途切换：CP 与 daemon 的不兼容协议升级必须通过双版本兼容或先停受理并排空在途实例完成。
