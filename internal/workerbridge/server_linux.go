package workerbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

const (
	maxConnections = 8
	startLimit     = 5 * time.Second
	sendLimit      = 2 * time.Second
	pingInterval   = 10 * time.Second
	pongLimit      = 5 * time.Second
	drainLimit     = 5 * time.Second
)

type bridge struct {
	ctx            context.Context
	uid, workspace string
	slots          chan struct{}
	workspaceSlots chan struct{}
	fatal          chan error
	command        func(startRequest, *os.File) (*exec.Cmd, error)
}

// Run serves the Linux resident bridge until shutdown or an unrecoverable reap failure.
func Run(ctx context.Context) error {
	uid := os.Getenv("WORKER_BRIDGE_POD_UID")
	tlsConfig, err := workerTLS(uid, os.Getenv("WORKER_BRIDGE_TLS_CERT"), os.Getenv("WORKER_BRIDGE_TLS_KEY"), os.Getenv("WORKER_BRIDGE_CLIENT_CA"))
	if err != nil {
		return err
	}
	listen := os.Getenv("WORKER_BRIDGE_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:4601"
	}
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || !(addr.Addr().IsPrivate() || addr.Addr().IsLoopback()) || addr.Port() == 0 {
		return fmt.Errorf("WORKER_BRIDGE_LISTEN must be a private or loopback IP and nonzero port")
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("enable namespace init reaping: %w", err)
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen for Worker TLS: %w", err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b := &bridge{
		ctx: ctx, uid: uid, workspace: workspace, command: isolatedCommand,
		slots: make(chan struct{}, maxConnections), fatal: make(chan error, 1),
		workspaceSlots: make(chan struct{}, maxWorkspaceRequests),
	}
	var active sync.WaitGroup
	srv := &http.Server{
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: startLimit,
		WriteTimeout:      startLimit,
		IdleTimeout:       startLimit,
		MaxHeaderBytes:    8 * 1024,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			active.Add(1)
			defer active.Done()
			b.serve(w, r)
		}),
	}
	defer srv.Close()
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(listener, "", "") }()
	log.Printf("worker-bridge listening on %s", listener.Addr())
	select {
	case err := <-b.fatal:
		return err
	case err := <-served:
		return fmt.Errorf("serve Worker TLS: %w", err)
	case <-ctx.Done():
		// HTTP shutdown handles ordinary connections. WebSockets have their
		// own cancellation and are tracked separately after the upgrade.
		deadline, stop := context.WithTimeout(context.Background(), startLimit+stdinGrace+reapLimit)
		defer stop()
		if err := srv.Shutdown(deadline); err != nil {
			return fmt.Errorf("stop bridge HTTP server: %w", err)
		}
		done := make(chan struct{})
		go func() { active.Wait(); close(done) }()
		select {
		case <-done:
			select {
			case err := <-b.fatal:
				return err
			default:
				return nil
			}
		case <-deadline.Done():
			return fmt.Errorf("stop bridge sessions: %w", deadline.Err())
		}
	}
}

func (b *bridge) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		switch r.URL.Path {
		case workspaceEntriesEndpoint, workspaceFileEndpoint:
			b.serveWorkspace(w, r)
			return
		}
	}
	if r.URL.Path == workspaceDirEndpoint && (r.Method == http.MethodHead || r.Method == http.MethodPost) {
		b.serveWorkspace(w, r)
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != endpoint {
		http.NotFound(w, r)
		return
	}
	if b.ctx.Err() != nil {
		http.Error(w, "worker shutting down", http.StatusServiceUnavailable)
		return
	}
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	default:
		http.Error(w, "worker bridge at capacity", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{subprotocol}})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != subprotocol {
		return
	}
	ws.SetReadLimit(maxData + 1)
	ctx, cancel := context.WithTimeout(b.ctx, startLimit)
	kind, msg, err := ws.Read(ctx)
	cancel()
	if err != nil {
		return
	}
	var req startRequest
	failure := "invalid_start"
	if kind == websocket.MessageText && len(msg) <= maxControl && decodeControl(msg, &req) == nil && req.Type == "START" {
		failure = "target_mismatch"
		if req.PodUID == b.uid {
			failure = b.launch(ws, req)
		}
	}
	if failure != "" {
		_ = sendControl(b.ctx, ws, control{Type: "START_FAILED", Error: failure})
	}
}

func (b *bridge) launch(ws *websocket.Conn, req startRequest) string {
	dir, err := workspaceDir(b.workspace, req.CWD)
	if err != nil {
		return "invalid_workspace"
	}
	cmd, err := b.command(req, dir)
	if err != nil {
		dir.Close()
		return "invalid_launch"
	}
	if b.ctx.Err() != nil {
		dir.Close()
		return ""
	}
	p, err := startProcess(cmd)
	dir.Close()
	if err != nil {
		return "spawn_failed"
	}
	if err := runSession(b.ctx, ws, p); err != nil {
		select {
		case b.fatal <- err:
		default:
		}
	}
	return ""
}

func sendControl(ctx context.Context, ws *websocket.Conn, frame control) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("encode worker control frame: %w", err)
	}
	return send(ctx, ws, websocket.MessageText, data)
}

func send(ctx context.Context, ws *websocket.Conn, kind websocket.MessageType, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	limit, cancel := context.WithTimeout(ctx, sendLimit)
	defer cancel()
	return ws.Write(limit, kind, data)
}

func keepAlive(ctx context.Context, ws *websocket.Conn, lost context.CancelFunc) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			limit, cancel := context.WithTimeout(ctx, pongLimit)
			err := ws.Ping(limit)
			cancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				lost()
				return
			}
		}
	}
}
