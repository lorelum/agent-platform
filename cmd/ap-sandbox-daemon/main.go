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

const hardExitCap = 18 * time.Second

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("ap-sandbox-daemon %s (protocol %s)\n", daemonVersion, daemonv1.ProtocolVersion)
		return
	}
	os.Exit(run())
}

func run() int {
	sandboxID := os.Getenv(daemonv1.EnvSandboxID)
	podUID := os.Getenv(daemonv1.EnvPodUID)
	deadlineRaw := os.Getenv(daemonv1.EnvDeadlineAt)
	idleRaw := os.Getenv(daemonv1.EnvIdleTimeoutSeconds)
	templateEnvRaw := os.Getenv(daemonv1.EnvTemplateEnvB64)
	network := os.Getenv(daemonv1.EnvNetwork)

	// Scrub contract control variables immediately so future child processes cannot inherit them.
	for _, k := range []string{
		daemonv1.EnvSandboxID,
		daemonv1.EnvPodUID,
		daemonv1.EnvDeadlineAt,
		daemonv1.EnvIdleTimeoutSeconds,
		daemonv1.EnvTemplateEnvB64,
		daemonv1.EnvNetwork,
	} {
		_ = os.Unsetenv(k)
	}

	if network == "" {
		network = daemonv1.NetworkNone
	}
	if !daemonv1.IsValidNetwork(network) {
		fmt.Fprintln(os.Stderr, "ap-sandbox-daemon: invalid network configuration")
		return 2
	}

	templateEnv, err := daemonv1.DecodeTemplateEnvB64(templateEnvRaw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ap-sandbox-daemon: invalid template env configuration")
		return 2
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

	// Fixed contract paths and port (never overridable by untrusted template image ENV).
	layout := sandboxdaemon.NewLayout(daemonv1.MountWorkRoot, daemonv1.MountStateDir)
	if err := layout.CheckStartup(); err != nil {
		fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: startup layout check failed: %v\n", err)
		return 2
	}

	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID:     sandboxID,
		PodUID:        podUID,
		DaemonVersion: daemonVersion,
		WorkRoot:      daemonv1.MountWorkRoot,
		Network:       network,
		DeadlineAt:    deadlineAt,
		IdleTimeout:   time.Duration(idleSec) * time.Second,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: invalid configuration: %v\n", err)
		return 2
	}

	listenAddr := fmt.Sprintf(":%d", daemonv1.ListenPort)
	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
		ListenAddr: listenAddr,
		TLSDir:     daemonv1.MountTLSDir,
		State:      sm,
		Layout:     layout,
		Exec: &sandboxdaemon.ExecConfig{
			TemplateEnv: templateEnv,
		},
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

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if d, ok := sm.NextTimerDelay(); ok {
			timer.Reset(d)
		}
	}
	resetTimer()

	for {
		select {
		case sig := <-sigCh:
			exitCode := sandboxdaemon.ExitCodeSIGTERM
			if sig == syscall.SIGINT {
				exitCode = sandboxdaemon.ExitCodeSIGINT
			}
			sm.TriggerSignalTerminate(exitCode)
		case <-sm.TimerWakeChan():
			resetTimer()
		case <-timer.C:
			sm.CheckLocalTimers()
			resetTimer()
		case err := <-serveErr:
			if err != nil {
				fmt.Fprintf(os.Stderr, "ap-sandbox-daemon: server exited unexpectedly: %v\n", err)
				return 1
			}
			return daemonv1.ExitCodeGracefulStop
		case ev := <-sm.ShutdownChan():
			// http.Server.Shutdown waits for in-flight HTTP handlers (including
			// POST /v1/lifecycle/stop) to finish flushing their response cleanly,
			// then WaitActiveDone awaits bounded process-group/orphan reaping.
			budget := ev.Grace + 6*time.Second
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
