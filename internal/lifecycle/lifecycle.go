// Package lifecycle agent 生命周期编排（接口骨架）。
//
// ADR 0001 / AP-99：lifecycle = 编排面（agent 生老病死：create/start/stop/recycle）。
// 本包只定义接口（框架面完整）；client-go 真实现 P3 完整调度时落（回 paseo 后按需），
// 避免为骨架引入 client-go 巨依赖。
package lifecycle

import "context"

// AgentSpec 一个 agent 实例的期望状态（对齐 storage.Agent + k8s 部署面）。
type AgentSpec struct {
	ID        string // 控制面 agent id
	Name      string // 展示名（如 codex-worker-1）
	Framework string // codex / opencode / pi
	// 资源（CPU/Memory requests/limits）——k8s 部署面
	CPURequest    string
	MemoryRequest string
	CPULimit      string
	MemoryLimit   string
	// Workspace PVC 名（共享工作区）
	WorkspacePVC string
}

// Status agent 运行状态（编排面视角，对齐 storage status）。
type Status string

const (
	StatusCreated   Status = "created"
	StatusRunning   Status = "running"
	StatusStopped   Status = "stopped"
	StatusRecycled  Status = "recycled"
	StatusFailed    Status = "failed"
)

// Manager 生命周期编排接口（骨架——实现 P3 落 client-go）。
type Manager interface {
	// Create 创建 agent（登记 + 起容器骨架）。
	Create(ctx context.Context, spec AgentSpec) error
	// Start 启动 agent。
	Start(ctx context.Context, id string) error
	// Stop 停止 agent（保留数据）。
	Stop(ctx context.Context, id string) error
	// Recycle 回收 agent（idle 释放，保留 PVC）。
	Recycle(ctx context.Context, id string) error
	// Status 查 agent 状态。
	Status(ctx context.Context, id string) (Status, error)
}
