package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/pod"
)

// runExecPodCommand 处理执行 Pod 里的 `inputs` / `collector` 子命令（ADR 0020 决策 5）。
// 非这两个子命令返回 false，交给常规 CP 启动流程。
func runExecPodCommand(args []string) (handled bool, exitCode int) {
	if len(args) == 0 || (args[0] != "inputs" && args[0] != "collector") {
		return false, 0
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("cmd", args[0])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	run := pod.RunInputs
	if args[0] == "collector" {
		run = pod.RunCollector
	}
	if err := run(ctx, os.Getenv, log); err != nil {
		log.Error("exited with error", "err", err)
		return true, 1
	}
	return true, 0
}
