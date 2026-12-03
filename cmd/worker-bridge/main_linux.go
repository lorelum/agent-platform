//go:build linux

package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/lorelum/agent-platform/internal/workerbridge"
)

func main() {
	if filepath.Base(os.Args[0]) == "worker-terminal-shell" {
		if err := workerbridge.RunTerminalShell(); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := workerbridge.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
