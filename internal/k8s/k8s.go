// Package k8s k8s 交互唯一下沉点（provisioner + status watcher）。
//
// ADR 0001 / issue #81：本包是仓库唯一允许直接 import k8s.io/* 的包；
// 上层（http/lifecycle/session/storage/cmd）只见本文件定义的项目自有模型
// 与 WorkerOperator 窄接口，不接触 client-go 类型。worker 对象结构由
// embed 模板渲染（源自已随 #110 退役的 baseline codex-worker 模板，差异
// 见 issue #81：镜像 tag pin（baseline-vX.Y）、per-worker ConfigMap、
// worker 单键 selector）。
package k8s

import "context"

// 平台统一标签键（issue #81 拍板；renderer 注入与 Adopt 归属校验共用此单一来源）。
const (
	LabelManagedBy   = "app.kubernetes.io/managed-by"
	LabelContainerID = "agentplatform.io/container-id"
	LabelFramework   = "agentplatform.io/framework"
	LabelWorker      = "worker"
	LabelOrphan      = "agentplatform.io/orphan"
	ManagedByValue   = "agent-platform"

	// 保留已有 Pod template 标签，避免仅为清理标签滚动 worker；不进 selector。
	LabelAppLegacy = "app"
	AppLegacyCodex = "codex-worker"

	// AnnotationRestartedAt：Restart 通过更新该 annotation 触发 Deployment
	// 滚动重建（不手工删 Pod，避免与 Deployment reconcile 竞态）。
	AnnotationRestartedAt = "agentplatform.io/restarted-at"

	// AnnotationDisplayName：展示名（WorkerSpec.Name）只进 annotation，
	// 不参与对象命名（命名由 ContainerID 唯一决定）。
	AnnotationDisplayName = "agentplatform.io/name"
)

// ImageSpec tag-pinned 镜像（共享发布 tag baseline-vX.Y）。不可变性由发布
// 纪律保证：tag 仅 CI 写入且严禁复用（见 deploy/baseline/README 升级路径）；
// Tag 为空或非发布形态在渲染入口被拒绝（fail-closed）。
type ImageSpec struct {
	Repository string // 如 ghcr.io/lorelum/agent-platform/codex-worker（不含 tag/digest）
	Tag        string // baseline-vX.Y（共享发布 tag）
}

// ResourceValues 资源量（Kubernetes quantity 字符串，如 250m / 2 / 512Mi / 4Gi）。
type ResourceValues struct {
	CPU    string
	Memory string
}

// ResourceSpec 容器资源。渲染入口用 quantity 规则校验，非法即 ErrInvalidSpec。
type ResourceSpec struct {
	Requests ResourceValues
	Limits   ResourceValues
}

// SecretRef Secret 引用（三元组）。渲染为 env.valueFrom.secretKeyRef，
// Secret 明文不进入模板 / 渲染结果 / 日志（红线）。
type SecretRef struct {
	EnvVar     string // 容器内 env 变量名，如 PASEO_PASSWORD
	SecretName string // 如 happy-secrets
	Key        string // 如 codex-ws-token
}

// OMPProjection is the accepted OMP file projection contract. ConfigYAML is
// ordinary text (credentials are rejected there); ModelsSHA256 refers to the
// exact instance Secret bytes and is verified on every recovery path.
type OMPProjection struct {
	ConfigYAML   string
	ConfigSHA256 string
	ModelsSHA256 string
}

// ConfigProjection carries prepared file contents for the fixed ConfigMap keys.
// Native owners validate their formats; Kubernetes only projects these bytes.
type ConfigProjection struct {
	ConfigTOML        string // config.toml（Codex 初始配置模板，启动时复制到 PVC）
	ModelCatalogJSON  string // model-catalog.json（config.toml 的 model_catalog_json 指向）
	PaseoConfigJSON   string // paseo-config.json（daemon 首启初始化模板）
	DesiredConfigJSON string // desired-config.json（L3 desired config 整体存放）
}

// WorkerSpec 一个 worker 的期望状态（对齐 storage.Container + 部署面参数）。
type WorkerSpec struct {
	ContainerID string // 默认对象命名主键（ExistingRefs 可覆盖）：Deployment/Service=<id>，ConfigMap=<id>-config，PVC=<id>-{workspace,codex,paseo}
	Name        string // 展示名（仅进 annotation）
	Framework   string // 当前仅 codex
	Namespace   string // 由 control-plane 配置提供，不落 storage.K8sRefs

	Image                ImageSpec
	AgentImages          map[string]ImageSpec
	Resources            ResourceSpec
	Config               ConfigProjection
	SecretRefs           []SecretRef
	WorkerContent        bool
	WorkerContentPending bool
	// GHVersion is the fixed combination's managed gh capability. An empty
	// Secret name supplies an empty directory, never inherited authorization.
	GHVersion    string
	GitHubSecret string

	// OMP carries the accepted config.yml and the exact hashes of both
	// projected files. Required when AgentImages contains "omp"; absent
	// otherwise. models.yml itself lives only in the instance Secret.
	OMP *OMPProjection

	// Replicas 期望副本数覆盖（#117 释放/唤醒）：nil = 模板默认 1（零值安全，
	// 既有构造方与 golden 不感知）；released 容器由 workerSpec 显式置 &0，
	// reconcile Replicas 对拍据此收敛（防 drift 第五起：CAS 先行 + 期望态推导）。
	Replicas *int32

	// ExistingRefs uses verified persisted volume roles and identity. Recovery
	// does not need a surviving Deployment or an ordered PVC inventory.
	ExistingRefs *ObjectRefs
}

// ObjectRefs 创建/接管成功后的对象引用（namespace 来自 control-plane 配置）。
type ObjectRefs struct {
	Namespace      string            `json:"namespace"`
	ContainerID    string            `json:"containerId"`
	Deployment     string            `json:"deployment"`
	Service        string            `json:"service"`
	ConfigMap      string            `json:"configMap"`
	PVCs           []string          `json:"pvcs,omitempty"` // Unclassified legacy/orphan inventory; not a supply layout.
	VolumeClaims   map[string]string `json:"volumeClaims"`
	IdentitySecret string            `json:"identitySecret"`
	// Secret owned IPC Secret（<containerID>-ipc，ADR 0005 决策 4）。
	// 名字确定：Provision 创建（先于 Deployment 卷引用），Adopt 不校验其存在
	//（dial 路径 GetOrCreate 自愈）；Release 不删它——由 registrar.Unregister
	// 清理（refs 记录供孤儿扫描覆盖五类对象）；purge（DeleteWithPVCs）随真删除
	// 一并删除。
	Secret string `json:"secret,omitempty"`
}

// ReconcileResult 是一次对拍的结果，Changed 表示本次实际更新了对象；
// ConfigMapChanged（#174）为 CM 单对象细分信号——激活链据此判定「catalog
// 内容是否变化」（Deployment/Service 的 drift 修复不应误触发生效语义）。
type ReconcileResult struct {
	Refs             ObjectRefs
	Changed          bool
	ConfigMapChanged bool
}

// WorkerOperator 面向业务动作的窄接口（issue #81 操作语义）：
//   - Provision：按身份 Secret → ConfigMap → 所需角色 PVC → Service → owned IPC Secret → Deployment
//     顺序创建（Deployment 最后，避免 Pod 在依赖缺失时启动——卷引用的 ipc
//     Secret 同理先建）；对已存在且归属一致的对象只校验不 patch（spec drift
//     修复归 M2-b3）；中途失败不跨对象回滚，靠幂等重试收敛。
//   - Adopt：显式接管已存在且归属匹配的完整对象集合；不匹配返回 ErrConflict，
//     不完整返回 ErrIncomplete，不静默覆盖。
//   - Scale：仅 0 ↔ 1（0 保留全部对象与 PVC，只停 Pod）。
//   - Restart：更新 AnnotationRestartedAt 触发滚动重建，不手工删 Pod。
//   - Reconcile：只修复允许变更的字段，不修改不可变字段、不删除对象。
//   - ListManaged/MarkOrphan：列出并幂等标记平台对象（五类），绝不自动删除。
//   - DeleteWithPVCs：真删除登记的对象、角色 PVC 与所属 Secret。
//     （历史上有过"删三对象保 PVC"的 Delete 中间语义——Release 定型为 Scale 0、
//     purge 定型为 DeleteWithPVCs 后该语义无消费方，已删。）
type WorkerOperator interface {
	Provision(ctx context.Context, spec WorkerSpec) (ObjectRefs, error)
	// Resume validates original data/identity before writes; a missing Deployment
	// may be restored, but PVCs and identity are never recreated.
	Resume(ctx context.Context, spec WorkerSpec, refs ObjectRefs) (ObjectRefs, error)
	Adopt(ctx context.Context, spec WorkerSpec) (ObjectRefs, error)
	Reconcile(ctx context.Context, spec WorkerSpec) (ReconcileResult, error)
	ReconcileConfig(ctx context.Context, spec WorkerSpec) (ReconcileResult, error)
	ListManaged(ctx context.Context) ([]ObjectRefs, error)
	MarkOrphan(ctx context.Context, ref ObjectRefs) (bool, error)
	Scale(ctx context.Context, ref ObjectRefs, replicas int32) error
	Restart(ctx context.Context, ref ObjectRefs) error
	// DeleteWithPVCs retains the two-phase ownership check for every saved reference.
	DeleteWithPVCs(ctx context.Context, ref ObjectRefs) error
}
