// Package k8s implements environment resource ports using client-go.
package k8s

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

	// AnnotationStorageLayoutVersion declares a non-legacy resident storage
	// layout on Deployment metadata only (never PodTemplate metadata).
	AnnotationStorageLayoutVersion = "agentplatform.io/storage-layout-version"
)
