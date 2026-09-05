// Package k8s k8s 交互下沉点（接口骨架）。
//
// ADR 0001 / AP-99：k8s = lifecycle 的唯一下沉点（provisioner + status watcher）。
// 本包只定义接口（框架面完整）；client-go 真实现 P3 完整调度时落（回 paseo 后按需），
// 避免为骨架引入 client-go 巨依赖（单二进制体积 / 编译时间）。
package k8s

import "context"

// PodStatus 一个 worker pod 的观测状态。
type PodStatus struct {
	Name      string
	Phase     string // Pending|Running|Succeeded|Failed|Unknown
	Ready     bool
	Namespace string
}

// Client k8s 交互接口（provisioner + watcher 的骨架契约）。
type Client interface {
	// ListWorkers 列 agent worker pods。
	ListWorkers(ctx context.Context, namespace string) ([]PodStatus, error)
	// WatchWorkers 监听 worker pod 状态变化（status watcher）。
	WatchWorkers(ctx context.Context, namespace string, onEvent func(PodStatus)) error
	// ApplyManifest 应用一个部署清单（创建/更新 worker deployment）。
	ApplyManifest(ctx context.Context, manifest []byte) error
	// DeleteWorker 删除 worker deployment（保留 PVC）。
	DeleteWorker(ctx context.Context, namespace, name string) error
}
