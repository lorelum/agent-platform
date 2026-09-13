package lifecycle

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/runtime"
)

// ipcPort worker Service 的 IPC 端口（ADR 0005：4600 随监听者加入）。
const ipcPort = 4600

// ManagerRegistrar 是 RuntimeRegistrar 的真实现（#88）：经 runtime.Manager
// 注册/注销容器通道。桥接层放本包（环境级 owner，04 §5.1 两级协调）——
// k8s.ObjectRefs → 拨号地址的翻译需要 k8s 类型，而 runtime 包不 import k8s。
type ManagerRegistrar struct {
	manager   *runtime.Manager
	tokens    runtime.TokenSource
	namespace string
	logger    *slog.Logger
}

// NewManagerRegistrar 创建 registrar（main 装配：Manager + k8s TokenSource）。
func NewManagerRegistrar(manager *runtime.Manager, tokens runtime.TokenSource, namespace string, logger *slog.Logger) *ManagerRegistrar {
	if logger == nil {
		logger = slog.Default()
	}
	return &ManagerRegistrar{manager: manager, tokens: tokens, namespace: namespace, logger: logger}
}

// Register 注册通道并等待一次完整握手（dial + hello，#87 语义：hello-ok 即注册）。
func (r *ManagerRegistrar) Register(ctx context.Context, containerID string, refs k8s.ObjectRefs) error {
	ns := refs.Namespace
	if ns == "" {
		ns = r.namespace
	}
	addr := fmt.Sprintf("%s.%s.svc.cluster.local:%d", refs.Service, ns, ipcPort)
	if err := r.manager.Register(ctx, containerID, addr); err != nil {
		return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
	}
	return nil
}

// Unregister 注销通道并清理 owned ipc Secret（与引用型共享 Secret 的保留语义
// 区分，ADR 0005 决策 4）。Secret 清理失败不阻断 Release——孤儿由 ListManaged
// 五类扫描兜底标注。
func (r *ManagerRegistrar) Unregister(ctx context.Context, containerID string) error {
	if err := r.manager.Unregister(ctx, containerID); err != nil {
		return err
	}
	if err := r.tokens.Delete(ctx, containerID); err != nil {
		r.logger.Warn("ipc secret 清理失败（孤儿扫描兜底）", "container", containerID, "err", err)
	}
	return nil
}
