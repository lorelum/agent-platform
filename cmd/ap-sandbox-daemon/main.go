package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
)

var daemonVersion = "0.1.0"

const (
	localTimerInterval = 500 * time.Millisecond
	stopFlushDelay     = 150 * time.Millisecond
	hardExitCap        = 15 * time.Second
)

func main() {
	os.Exit(run())
}

func run() int {
	sandboxID := os.Getenv(daemonv1.EnvSandboxID)
	podUID := os.Getenv(daemonv1.EnvPodUID)
	deadlineRaw := os.Getenv(daemonv1.EnvDeadlineAt)
	idleRaw := os.Getenv(daemonv1.EnvIdleTimeoutSeconds)
	listenAddr := envOrDefault(daemonv1.EnvListenAddr, fmt.Sprintf(":%d", daemonv1.ListenPort))
	tlsDir := envOrDefault(daemonv1.EnvTLSDir, daemonv1.MountTLSDir)
	workRoot := envOrDefault(daemonv1.EnvWorkRoot, daemonv1.MountWorkRoot)
	stateDir := envOrDefault(daemonv1.EnvStateDir, daemonv1.MountStateDir)

	// Scrub control environment variables immediately so child processes can never inherit them.
	for _, k := range []string{
		daemonv1.EnvSandboxID,
		daemonv1.EnvPodUID,
		daemonv1.EnvDeadlineAt,
		daemonv1.EnvIdleTimeoutSeconds,
		daemonv1.EnvListenAddr,
		daemonv1.EnvTLSDir,
		daemonv1.EnvWorkRoot,
		daemonv1.EnvStateDir,
	} {
		_ = os.Unsetenv(k)
	}

	deadlineAt, err := time.Parse(time.RFC3339, deadlineRaw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ap-sandbox-daemon: invalid deadline configuration")
		return 2
	}
	idleSec, err := strconv.Atoi(idleRaw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ap-sandbox-daemon: invalid idle timeout configuration")
		return 2
	}

	layout := sandboxdaemon.NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: startup layout check failed: %v\n", err)
		return 2
	}

	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID:            sandboxID,
		PodUID:               podUID,
		DaemonVersion:        daemonVersion,
		WorkRoot:             workRoot,
		DeadlineAt:           deadlineAt,
		IdleTimeout:          time.Duration(idleSec) * time.Second,
		WorkspacePreexisting: false,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: invalid configuration: %v\n", err)
		return 2
	}

	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
		ListenAddr: listenAddr,
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ap-sandbox-daemon: TLS server initialization failed")
		return 2
	}

	rawLn, err := net.Listen("tcp", listenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: listen failed: %v\n", err)
		return 2
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)

	reaperDone := make(chan struct{})
	defer close(reaperDone)
	sandboxdaemon.StartZombieReaper(reaperDone)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	serveErr := make(chan error, 1)
	go func() {
		err := srv.HTTPServer().Serve(tlsLn)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	ticker := time.NewTicker(localTimerInterval)
	defer ticker.Stop()

	for {
		select {
		case <-sigCh:
			sm.TriggerSignalStop()
		case <-ticker.C:
			sm.CheckLocalTimers()
		case err := <-serveErr:
			if err != nil {
				fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: server exited unexpectedly: %v\n", err)
				return 1
			}
			return daemonv1.ExitCodeGracefulStop
		case ev := <-sm.ShutdownChan():
			// Allow in-flight /v1/lifecycle/stop response to flush before closing listener.
			time.Sleep(stopFlushDelay)
			budget := ev.Grace + 2*time.Second
			if budget > hardExitCap {
				budget = hardExitCap
			}
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			_ = srv.HTTPServer().Shutdown(ctx)
			_ = sm.WaitActiveDone(ctx)
			cancel()
			return ev.ExitCode
		}
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
