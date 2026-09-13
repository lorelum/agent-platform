package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
)

// restoreTimeout 单容器注册上限：Manager.Register 内部 waitHealthy 会拨号
// 等健康，恢复循环不能被单个不可达 worker 无限期拖住。
const restoreTimeout = 15 * time.Second

// RestoreRunning tcp 部署态启动恢复（#92）：adopt CLI 与 server 是独立进程，
// DB 里的 running 容器（含 adopted）不会自动出现在 Manager 内存态——server
// 启动时对每个 running 容器尽力 Register（refs 从 DB 恢复，缺省按 ID 推导）。
// 单容器失败只告警不中断：handle 已进 Manager 保持退避重连（#88 语义），
// 后续会话调用仍可自愈。
func RestoreRunning(ctx context.Context, store *storage.Store, reg RuntimeRegistrar, namespace string, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	containers, err := store.ListContainers(ctx)
	if err != nil {
		logger.Error("启动恢复：list containers 失败", "err", err)
		return
	}
	for _, c := range containers {
		if c.Status != "running" {
			continue
		}
		refs := refsFromStoredOrID(c, namespace)
		cctx, cancel := context.WithTimeout(ctx, restoreTimeout)
		if err := reg.Register(cctx, c.ID, refs); err != nil {
			logger.Warn("启动恢复：runtime 通道未就绪（保持退避重连）", "container", c.ID, "err", err)
		} else {
			logger.Info("启动恢复：runtime 通道已注册", "container", c.ID, "service", refs.Service)
		}
		cancel()
	}
}
