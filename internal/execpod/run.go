package execpod

import (
	"context"
	"fmt"
	"log/slog"
	"net"
)

// RunInputs 是 `control-plane inputs` 子命令：监听，收到并解包输入后返回 nil。
func RunInputs(ctx context.Context, getenv func(string) string, log *slog.Logger) error {
	cfg, err := InputsConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	in, err := NewInputs(cfg, log)
	if err != nil {
		return err
	}
	defer in.Close()
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	log.Info("inputs listening", "addr", ln.Addr().String())
	return in.Serve(ctx, ln)
}

// RunCollector 是 `control-plane collector` 子命令：服务到 CP 调用 /done。
// 端口被任务抢占时 Listen 失败，进程退出，收集不可用（任务读不到密钥，无法伪造产物）。
func RunCollector(ctx context.Context, getenv func(string) string, log *slog.Logger) error {
	cfg, err := CollectorConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	c, err := NewCollector(cfg, NewLinuxProcs(), log)
	if err != nil {
		return err
	}
	defer c.Close()
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	log.Info("collector listening", "addr", ln.Addr().String(), "task_uid", cfg.TaskUID)
	return c.Serve(ctx, ln)
}
