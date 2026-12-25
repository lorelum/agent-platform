package sandboxdaemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

func startTestServerWithNetwork(t *testing.T, pki *testPKI, sandboxID, podUID, network string, clock func() time.Time) (*Server, *StateMachine, Layout, string) {
	t.Helper()
	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	layout := NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		t.Fatalf("CheckStartup: %v", err)
	}
	now := clock()
	sm, err := NewStateMachine(StateConfig{
		SandboxID:   sandboxID,
		PodUID:      podUID,
		WorkRoot:    workRoot,
		Network:     network,
		DeadlineAt:  now.Add(30 * time.Minute),
		IdleTimeout: 5 * time.Minute,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("NewStateMachine: %v", err)
	}
	tlsDir := writeInstanceTLS(t, pki, sandboxID)
	srv, err := NewServer(ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(ctx)
	})
	return srv, sm, layout, rawLn.Addr().String()
}

func TestDaemonB1ReadyCapabilityAndGatewayInjectionContract(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	sbID := "11111111-1111-4111-8111-111111111111"
	podUID := "22222222-2222-4222-8222-222222222222"
	fp := "sha256:" + strings.Repeat("c", 64)

	t.Run("offline daemon reports none/false and rejects injectGateway=true even with headers", func(t *testing.T) {
		_, _, _, addr := startTestServerWithNetwork(t, pki, sbID, podUID, daemonv1.NetworkNone, clock)
		client := newTestClient(t, pki, sbID, pki.cpClientCert)
		baseHdrs := map[string]string{
			daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID: sbID,
			daemonv1.HeaderPodUID:    podUID,
		}
		resp, body := doReq(t, client, http.MethodGet, addr, daemonv1.PathReady, baseHdrs, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ready status = %d body=%s", resp.StatusCode, string(body))
		}
		var ready struct {
			Network                   string `json:"network"`
			GatewayInjectionSupported *bool  `json:"gatewayInjectionSupported"`
		}
		if err := json.Unmarshal(body, &ready); err != nil {
			t.Fatal(err)
		}
		if ready.Network != daemonv1.NetworkNone || ready.GatewayInjectionSupported == nil || *ready.GatewayInjectionSupported {
			t.Fatalf("offline ready mismatch: %s", body)
		}

		hdrs := map[string]string{
			daemonv1.HeaderProtocol:     daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID:    sbID,
			daemonv1.HeaderPodUID:       podUID,
			daemonv1.HeaderGatewayURL:   daemonv1.GatewayExecURL,
			daemonv1.HeaderGatewayToken: "valid-token-value",
		}
		execBody, _ := json.Marshal(daemonv1.ExecRequest{
			ExecID: "33333333-3333-4333-8333-333333333333", OpKey: "op-1", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(now.Add(time.Minute)),
			InjectGateway:       true,
		})
		resp, body = doReq(t, client, http.MethodPost, addr, daemonv1.PathExecs, hdrs, string(execBody))
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), daemonv1.ErrCodeInjectGatewayDisallowed) {
			t.Fatalf("offline injectGateway=true must return 422 INJECT_GATEWAY_DISALLOWED, got %d %s", resp.StatusCode, string(body))
		}
	})

	t.Run("gateway-only daemon advertises capability, rejects missing/stray headers, and isolates child env", func(t *testing.T) {
		srv, _, _, addr := startTestServerWithNetwork(t, pki, sbID, podUID, daemonv1.NetworkGatewayOnly, clock)
		client := newTestClient(t, pki, sbID, pki.cpClientCert)
		baseHdrs := map[string]string{
			daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID: sbID,
			daemonv1.HeaderPodUID:    podUID,
		}
		resp, body := doReq(t, client, http.MethodGet, addr, daemonv1.PathReady, baseHdrs, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ready status = %d body=%s", resp.StatusCode, string(body))
		}
		var ready daemonv1.ReadyResponse
		if err := json.Unmarshal(body, &ready); err != nil {
			t.Fatal(err)
		}
		if ready.Network != daemonv1.NetworkGatewayOnly || !ready.GatewayInjectionSupported {
			t.Fatalf("gateway-only ready mismatch: network=%q supported=%v", ready.Network, ready.GatewayInjectionSupported)
		}

		// injectGateway=true without credentials -> 422 INJECT_GATEWAY_DISALLOWED.
		execBodyTrue, _ := json.Marshal(daemonv1.ExecRequest{
			ExecID: "33333333-3333-4333-8333-333333333334", OpKey: "op-missing", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(now.Add(time.Minute)),
			InjectGateway:       true,
		})
		resp, body = doReq(t, client, http.MethodPost, addr, daemonv1.PathExecs, baseHdrs, string(execBodyTrue))
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), daemonv1.ErrCodeInjectGatewayDisallowed) {
			t.Fatalf("missing creds must return 422 INJECT_GATEWAY_DISALLOWED, got %d %s", resp.StatusCode, string(body))
		}

		// injectGateway=false with stray token header -> 400 INVALID_ARGUMENT.
		strayHdrs := map[string]string{
			daemonv1.HeaderProtocol:     daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID:    sbID,
			daemonv1.HeaderPodUID:       podUID,
			daemonv1.HeaderGatewayToken: "stray-token",
		}
		execBodyFalse, _ := json.Marshal(daemonv1.ExecRequest{
			ExecID: "33333333-3333-4333-8333-333333333335", OpKey: "op-stray", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(now.Add(time.Minute)),
			InjectGateway:       false,
		})
		resp, body = doReq(t, client, http.MethodPost, addr, daemonv1.PathExecs, strayHdrs, string(execBodyFalse))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), daemonv1.ErrCodeInvalidArgument) {
			t.Fatalf("stray token header on injectGateway=false must return 400, got %d %s", resp.StatusCode, string(body))
		}

		// Child env whitelist: non-injected exec MUST NOT contain AP_GATEWAY_*; injected exec gets ONLY AP_GATEWAY_URL + AP_GATEWAY_TOKEN.
		plainEnv, _ := srv.execRunner.buildWhitelistedEnv(map[string]string{"CODEX_HOME": "/work/inputs/codex-home"}, nil)
		for _, kv := range plainEnv {
			if strings.HasPrefix(kv, "AP_") {
				t.Fatal("non-injected child env must not contain AP_* var")
			}
		}
		injEnv, _ := srv.execRunner.buildWhitelistedEnv(map[string]string{"CODEX_HOME": "/work/inputs/codex-home"}, &ExecGatewayCredentials{
			URL:   daemonv1.GatewayExecURL,
			Token: "tok-ephemeral-1",
		})
		if !slices.Contains(injEnv, "AP_GATEWAY_URL="+daemonv1.GatewayExecURL) ||
			!slices.Contains(injEnv, "AP_GATEWAY_TOKEN=tok-ephemeral-1") ||
			!slices.Contains(injEnv, "CODEX_HOME=/work/inputs/codex-home") {
			t.Fatal("injected child env missing expected vars")
		}
		for _, kv := range injEnv {
			if strings.HasPrefix(kv, "AP_DAEMON_") {
				t.Fatal("injected child env leaked daemon control var")
			}
		}
	})

	t.Run("internet daemon disables injection while internet-gateway enables per-exec injection", func(t *testing.T) {
		baseHdrs := map[string]string{
			daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID: sbID,
			daemonv1.HeaderPodUID:    podUID,
		}
		client := newTestClient(t, pki, sbID, pki.cpClientCert)

		// internet mode: Ready reports internet / false and rejects injectGateway=true even with headers.
		_, _, _, netAddr := startTestServerWithNetwork(t, pki, sbID, podUID, daemonv1.NetworkInternet, clock)
		resp, body := doReq(t, client, http.MethodGet, netAddr, daemonv1.PathReady, baseHdrs, "")
		var netReady daemonv1.ReadyResponse
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &netReady) != nil || netReady.Network != daemonv1.NetworkInternet || netReady.GatewayInjectionSupported {
			t.Fatalf("internet ready mismatch: status=%d body=%s", resp.StatusCode, string(body))
		}
		injHdrs := map[string]string{
			daemonv1.HeaderProtocol:     daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID:    sbID,
			daemonv1.HeaderPodUID:       podUID,
			daemonv1.HeaderGatewayURL:   daemonv1.GatewayExecURL,
			daemonv1.HeaderGatewayToken: "valid-token-value",
		}
		execBody, _ := json.Marshal(daemonv1.ExecRequest{
			ExecID: "33333333-3333-4333-8333-333333333336", OpKey: "op-net-inj", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(now.Add(time.Minute)),
			InjectGateway:       true,
		})
		resp, body = doReq(t, client, http.MethodPost, netAddr, daemonv1.PathExecs, injHdrs, string(execBody))
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), daemonv1.ErrCodeInjectGatewayDisallowed) {
			t.Fatalf("internet injectGateway=true must return 422 INJECT_GATEWAY_DISALLOWED, got %d %s", resp.StatusCode, string(body))
		}

		// internet-gateway mode: Ready reports internet-gateway / true, rejects missing creds, and rejects stray headers on false.
		_, _, _, dualAddr := startTestServerWithNetwork(t, pki, sbID, podUID, daemonv1.NetworkInternetGateway, clock)
		resp, body = doReq(t, client, http.MethodGet, dualAddr, daemonv1.PathReady, baseHdrs, "")
		var dualReady daemonv1.ReadyResponse
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &dualReady) != nil || dualReady.Network != daemonv1.NetworkInternetGateway || !dualReady.GatewayInjectionSupported {
			t.Fatalf("internet-gateway ready mismatch: status=%d body=%s", resp.StatusCode, string(body))
		}
		resp, body = doReq(t, client, http.MethodPost, dualAddr, daemonv1.PathExecs, baseHdrs, string(execBody))
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), daemonv1.ErrCodeInjectGatewayDisallowed) {
			t.Fatalf("internet-gateway missing creds must return 422 INJECT_GATEWAY_DISALLOWED, got %d %s", resp.StatusCode, string(body))
		}
	})
}
