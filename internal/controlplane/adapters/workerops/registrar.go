package workerops

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

// ipcPort worker Service 的 IPC 端口（ADR 0005：4600 随监听者加入）。
const ipcPort = 4600

// DefaultRuntimeDialTemplate 默认拨号地址（集群内 FQDN）。集群内控制面
// （#132 常驻化）零配置直用；host 形态（回滚包）经 env 覆盖（#91 桥接保留）。
const DefaultRuntimeDialTemplate = "{{service}}.{{namespace}}.svc.cluster.local:{{port}}"

// formatDialAddr 应用拨号模板：占位符 {{service}}/{{namespace}}/{{port}}；
// 模板为空用默认。字面地址（无占位符）合法——单存量 worker 的 host 形态场景。
func formatDialAddr(tmpl, service, namespace string, port int) string {
	if tmpl == "" {
		tmpl = DefaultRuntimeDialTemplate
	}
	return strings.NewReplacer(
		"{{service}}", service,
		"{{namespace}}", namespace,
		"{{port}}", strconv.Itoa(port),
	).Replace(tmpl)
}

// ManagerRegistrar implements environment.RuntimeRegistrar by translating
// resource references into runtime transport addresses.
type ManagerRegistrar struct {
	manager      *Manager
	tokens       TokenSource
	namespace    string
	dialTemplate string
	logger       *slog.Logger
}

// NewManagerRegistrar 创建 registrar（main 装配：Manager + k8s TokenSource；
// dialTemplate 来自 config.RuntimeDialTemplate，空 = 集群内 FQDN 默认）。
func NewManagerRegistrar(manager *Manager, tokens TokenSource, namespace, dialTemplate string, logger *slog.Logger) *ManagerRegistrar {
	if logger == nil {
		logger = slog.Default()
	}
	return &ManagerRegistrar{manager: manager, tokens: tokens, namespace: namespace, dialTemplate: dialTemplate, logger: logger}
}

// Register 注册通道并等待一次完整握手（dial + hello，#87 语义：hello-ok 即注册）。
func (r *ManagerRegistrar) Register(ctx context.Context, containerID string, refs environment.ObjectRefs) error {
	if err := r.manager.Register(ctx, containerID, r.dialAddr(refs)); err != nil {
		return fmt.Errorf("%w: %v", environment.ErrRuntimeUnavailable, err)
	}
	return nil
}

// HealthyPodUID returns only the UID from the active authenticated hello.
func (r *ManagerRegistrar) HealthyPodUID(containerID string) string {
	snapshot, ok := r.manager.Snapshot(containerID)
	if !ok || snapshot.State != StateHealthy {
		return ""
	}
	return snapshot.PodUID
}

func (r *ManagerRegistrar) PodChanges() <-chan struct{} { return r.manager.PodChanges() }

// PaseoPodState leaves the target unknown until this CP has authenticated a Pod.
func (r *ManagerRegistrar) PaseoPodState(id string) (uid string, connected bool) {
	snapshot, ok := r.manager.Snapshot(id)
	if !ok {
		return "", false
	}
	return snapshot.PodUID, snapshot.State == StateHealthy
}

// Attach 只登记连接意图：handle 缺失即启动后台连接，不等待健康。
func (r *ManagerRegistrar) Attach(containerID string, refs environment.ObjectRefs) (bool, error) {
	return r.manager.Attach(containerID, r.dialAddr(refs)), nil
}

func (r *ManagerRegistrar) dialAddr(refs environment.ObjectRefs) string {
	ns := refs.Namespace
	if ns == "" {
		ns = r.namespace
	}
	return formatDialAddr(r.dialTemplate, refs.Service, ns, ipcPort)
}

// Unregister 注销通道并清理 owned ipc Secret（与引用型共享 Secret 的保留语义
// 区分，ADR 0005 决策 4）。Secret 清理失败显式上抛——Release 不标记
// released，重复 DELETE 可重试清理（review #90 F1：吞错会让含凭据的 Secret
// 永久遗留——released 容器被幂等早退跳过，孤儿扫描也只覆盖行已删的场景）。
func (r *ManagerRegistrar) Unregister(ctx context.Context, containerID string) error {
	if err := r.manager.Unregister(ctx, containerID); err != nil {
		return err
	}
	if err := r.tokens.Delete(ctx, containerID); err != nil {
		return fmt.Errorf("清理 owned ipc secret: %w", err)
	}
	return nil
}
