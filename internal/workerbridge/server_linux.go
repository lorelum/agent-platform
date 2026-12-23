package workerbridge

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workerbridge/pgreap"
	"github.com/lorelum/agent-platform/internal/workerbridge/runhost"
	"github.com/lorelum/agent-platform/internal/workercontract"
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
	skillsBusy     atomic.Bool
	openSkills     func() (*workerSkills, error)
	fatal          chan error
	command        func(startRequest, *os.File) (*exec.Cmd, error)
	writersMu      sync.Mutex
	writers        map[writerIdentity]struct{}
}

type writerIdentity struct {
	launch, key string
}

// Run serves the Linux resident bridge until shutdown or an unrecoverable reap failure.
func Run(ctx context.Context) error {
	uid := os.Getenv("WORKER_BRIDGE_POD_UID")
	tlsConfig, err := workerTLS(uid, os.Getenv("WORKER_BRIDGE_TLS_CERT"), os.Getenv("WORKER_BRIDGE_TLS_KEY"), os.Getenv("WORKER_BRIDGE_CLIENT_CA"))
	if err != nil {
		return err
	}
	bridgeTLS, runEnabled, err := runClientTLS(tlsConfig)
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
	if terminalListen := os.Getenv("WORKER_TERMINAL_LISTEN"); terminalListen != "" {
		terminalAddress, err := netip.ParseAddrPort(terminalListen)
		workerID, _, _ := strings.Cut(os.Getenv("PASEO_WORKER_HOST"), ".")
		if err != nil || terminalAddress.Addr() != addr.Addr() || terminalAddress.Port() == 0 || workerID == "" {
			return fmt.Errorf("invalid private Worker terminal address or Host")
		}
		terminalListener, err := net.Listen("tcp", terminalListen)
		if err != nil {
			return fmt.Errorf("listen for Worker terminal TLS: %w", err)
		}
		stopReaping := pgreap.WatchOrphans()
		defer stopReaping()
		terminalDone := make(chan struct{})
		go func() {
			defer close(terminalDone)
			if err := serveTerminalPort(ctx, terminalListener, tlsConfig, workerID, uid); err != nil {
				log.Print(err)
			}
		}()
		defer func() {
			cancel()
			<-terminalDone
		}()
	}
	b := &bridge{
		ctx: ctx, uid: uid, workspace: workspace, command: isolatedCommand,
		slots: make(chan struct{}, maxConnections), fatal: make(chan error, 1),
		workspaceSlots: make(chan struct{}, maxWorkspaceRequests),
		openSkills:     openResidentSkills,
	}
	var runHost *runhost.Host
	if runEnabled {
		assetDir, err := runhost.ResolveRunnerDir()
		if err != nil {
			return err
		}
		if assetDir != "" {
			runHost, err = runhost.ResidentAt(ctx, uid, assetDir,
				isolatedRunCommandAt(assetDir),
				isolatedNativeToolWorkerCommandAt(assetDir),
			)
			if err != nil {
				return err
			}
			defer func() {
				cancel()
				runHost.Wait()
			}()
		}
	}
	var runs http.Handler
	if runHost != nil {
		runs = runHost
	}
	route := bridgeRoleHandler(http.HandlerFunc(b.serve), runs)
	var active sync.WaitGroup
	srv := &http.Server{
		TLSConfig:         bridgeTLS,
		ErrorLog:          newBridgeServerErrorLog(log.Default().Writer()),
		ReadHeaderTimeout: startLimit,
		WriteTimeout:      startLimit,
		IdleTimeout:       15 * time.Second,
		MaxHeaderBytes:    8 * 1024,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			active.Add(1)
			defer active.Done()
			route.ServeHTTP(w, r)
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

func bridgeRoleHandler(central, runs http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isRun := strings.HasPrefix(r.URL.Path, wire.Path)
		runClient := r.TLS != nil && len(r.TLS.PeerCertificates) != 0 &&
			roleCertificate(r.TLS.PeerCertificates[0], wire.RunIdentity, x509.ExtKeyUsageClientAuth) == nil
		if isRun != runClient {
			http.Error(w, "Worker bridge route forbidden for TLS client role", http.StatusForbidden)
			return
		}
		if isRun {
			if runs == nil {
				http.NotFound(w, r)
				return
			}
			if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(startLimit)); err != nil {
				http.Error(w, "Worker Run request deadline unavailable", http.StatusInternalServerError)
				return
			}
			runs.ServeHTTP(w, r)
			return
		}
		central.ServeHTTP(w, r)
	})
}

func (b *bridge) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == skillsEndpoint && b.openSkills != nil {
		b.serveSkills(w, r)
		return
	}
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
	if r.Method == http.MethodPost && r.URL.Path == workspaceGitEndpoint {
		b.serveWorkspaceGit(w, r)
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != workercontract.ProcessEndpoint {
		http.NotFound(w, r)
		return
	}
	if b.ctx.Err() != nil {
		http.Error(w, "worker shutting down", http.StatusServiceUnavailable)
		return
	}
	if !offersBridgeProtocol(r.Header) {
		http.Error(w, "worker bridge requires "+subprotocol, http.StatusBadRequest)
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
	ws.SetReadLimit(256)
	var prepare prepareRequest
	if failure := b.readLaunchControl(ws, &prepare); failure != "" {
		if failure != "disconnected" {
			_ = sendControl(b.ctx, ws, control{Type: "START_FAILED", Error: failure})
		}
		return
	}
	failure := ""
	switch {
	case prepare.Type != "PREPARE_START", !validWriterKey(prepare.WriterKey):
		failure = "invalid_start"
	case prepare.PodUID != b.uid:
		failure = "target_mismatch"
	case prepare.Launch != "codex-app-server" && prepare.Launch != "omp-rpc-ui":
		failure = "invalid_launch"
	default:
		writer := writerIdentity{launch: prepare.Launch, key: prepare.WriterKey}
		if b.reserveWriter(writer) {
			failure = b.servePrepared(ws, writer)
		} else {
			failure = "writer_busy"
		}
	}
	if failure != "" {
		_ = sendControl(b.ctx, ws, control{Type: "START_FAILED", Error: failure})
	}
}

func offersBridgeProtocol(headers http.Header) bool {
	for _, header := range headers.Values("Sec-WebSocket-Protocol") {
		for name := range strings.SplitSeq(header, ",") {
			if strings.TrimSpace(name) == subprotocol {
				return true
			}
		}
	}
	return false
}

func (b *bridge) reserveWriter(writer writerIdentity) bool {
	b.writersMu.Lock()
	defer b.writersMu.Unlock()
	if _, busy := b.writers[writer]; busy {
		return false
	}
	if b.writers == nil {
		b.writers = make(map[writerIdentity]struct{})
	}
	b.writers[writer] = struct{}{}
	return true
}

func (b *bridge) releaseWriter(writer writerIdentity) {
	b.writersMu.Lock()
	delete(b.writers, writer)
	b.writersMu.Unlock()
}

func (b *bridge) readLaunchControl(ws *websocket.Conn, dst any) string {
	ctx, cancel := context.WithTimeout(b.ctx, startLimit)
	defer cancel()
	kind, msg, err := ws.Read(ctx)
	if err != nil {
		return "disconnected"
	}
	if kind != websocket.MessageText || decodeControl(msg, dst) != nil {
		return "invalid_start"
	}
	return ""
}

func (b *bridge) servePrepared(ws *websocket.Conn, writer writerIdentity) string {
	p, failure := b.startPrepared(ws, writer)
	if p == nil {
		b.releaseWriter(writer)
		return failure
	}
	if err := runSession(b.ctx, ws, p, func() { b.releaseWriter(writer) }); err != nil {
		// Keep the reservation until the container stops if reap failed.
		select {
		case b.fatal <- err:
		default:
		}
	}
	return ""
}

func (b *bridge) startPrepared(ws *websocket.Conn, writer writerIdentity) (*process, string) {
	if sendControl(b.ctx, ws, control{Type: "START_PREPARED"}) != nil {
		return nil, ""
	}
	ws.SetReadLimit(maxControl)
	var req startRequest
	if failure := b.readLaunchControl(ws, &req); failure != "" {
		if failure == "disconnected" {
			return nil, ""
		}
		return nil, failure
	}
	switch {
	case req.Type != "START":
		return nil, "invalid_start"
	case req.PodUID != b.uid:
		return nil, "target_mismatch"
	case req.Launch != writer.launch:
		return nil, "invalid_launch"
	}
	ws.SetReadLimit(maxData + 1)
	dir, err := workspaceDir(b.workspace, req.CWD)
	if err != nil {
		return nil, "invalid_workspace"
	}
	cmd, err := b.command(req, dir)
	if err != nil {
		dir.Close()
		return nil, "invalid_launch"
	}
	if b.ctx.Err() != nil {
		dir.Close()
		return nil, ""
	}
	p, err := startProcess(cmd)
	dir.Close()
	if err != nil {
		return nil, "spawn_failed"
	}
	return p, ""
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

const tlsHandshakeErrorPrefix = "http: TLS handshake error from "

func newBridgeServerErrorLog(out io.Writer) *log.Logger {
	return log.New(&emptyTLSHandshakeEOFFilter{out: out}, "", log.LstdFlags)
}

type emptyTLSHandshakeEOFFilter struct {
	out io.Writer
}

func (f *emptyTLSHandshakeEOFFilter) Write(p []byte) (int, error) {
	if isEmptyTLSHandshakeEOF(string(p)) {
		return len(p), nil
	}
	return f.out.Write(p)
}

func isEmptyTLSHandshakeEOF(line string) bool {
	trimmed := strings.TrimRight(line, "\r\n")
	idx := strings.Index(trimmed, tlsHandshakeErrorPrefix)
	if idx < 0 {
		return false
	}
	rest := trimmed[idx+len(tlsHandshakeErrorPrefix):]
	addr, ok := strings.CutSuffix(rest, ": EOF")
	return ok && addr != "" && !strings.Contains(addr, ": ")
}
