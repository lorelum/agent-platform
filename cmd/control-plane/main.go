// control-plane —— AgentPlatform 控制面服务入口（Go 化 P1 骨架）
//
// P0: 最小可 build 入口 + /healthz。
// P1: 接入 config（env 加载）+ storage（SQLite 迁移）+ http（探针 + 认证 + agents API）。
// 模块落地顺序见 docs/adr/0001-go-migration.md。
package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"

	"github.com/lorelum/agent-platform/internal/config"
	httpsrv "github.com/lorelum/agent-platform/internal/http"
	"github.com/lorelum/agent-platform/internal/storage"
)

func main() {
	ctx := context.Background()

	// 1. config（env 加载；fail-closed：非法值启动即退出）
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// 2. logger（slog，级别走 config）
	var level slog.Level
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	// 3. storage（SQLite + goose 迁移）
	store, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("storage 打开失败", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	logger.Info("storage 就绪", "path", cfg.DBPath)

	// 4. http server（探针 + 认证 + API）
	srv := httpsrv.NewServer(cfg, store, logger)
	httpServer := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: srv.Handler(),
	}

	logger.Info("control-plane listening", "addr", cfg.ListenAddr)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("http server", "err", err)
		os.Exit(1)
	}
}
