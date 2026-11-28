package k8s_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	"golang.org/x/net/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestRemotePaseoAuthorityRoundTrip boots the release composition on a private
// Docker network. K8s observations use client-go; execution and IPC are real.
func TestRemotePaseoAuthorityRoundTrip(t *testing.T) {
	centralImage := os.Getenv("PASEO_REMOTE_CENTRAL_IMAGE")
	residentImage := os.Getenv("PASEO_REMOTE_RESIDENT_IMAGE")
	codexImage := os.Getenv("PASEO_REMOTE_CODEX_IMAGE")
	ompImage := os.Getenv("PASEO_REMOTE_OMP_IMAGE")
	if centralImage == "" && residentImage == "" && codexImage == "" && ompImage == "" {
		t.Skip("set the four PASEO_REMOTE image references")
	}
	if centralImage == "" || residentImage == "" || codexImage == "" || ompImage == "" {
		t.Fatal("Central, resident, Codex and OMP images are all required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newPaseoFixture(t, paseo.SessionTTL, t.TempDir())
	podUID := "fixture-writer"
	refs, password := f.create(t, labWorkerA, "owner-a", podUID, "10.1.2.3", f.central)
	refsB, passwordB := f.create(t, labWorkerB, "owner-b", "fixture-writer-b", "10.1.2.4", f.central)
	network := "ap-paseo-" + strings.ToLower(paseo.NewLeaseID())
	central := network + "-central"
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s failed: %v\n%s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cleanDocker := func(args ...string) {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if out, err := exec.CommandContext(cleanupCtx, "docker", args...).CombinedOutput(); err != nil {
			t.Errorf("docker cleanup: %v\n%s", err, out)
		}
	}
	removeContainer := func(name string) {
		if t.Failed() {
			logCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			out, err := exec.CommandContext(logCtx, "docker", "logs", "--tail", "30", name).CombinedOutput()
			t.Logf("%s logs (%v):\n%s", name, err, out)
		}
		cleanDocker("rm", "-f", name)
	}
	docker("network", "create", network)
	t.Cleanup(func() { cleanDocker("network", "rm", network) })

	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	cpHost := "ap-fixture-control-plane"
	cpRoute := []string{"--add-host", cpHost + ":host-gateway"}
	if runtime.GOOS == "windows" {
		cpHost = "host.docker.internal"
		cpRoute = nil
	}
	_, centralFiles := f.authorityHTTPS(t, listener, cpHost)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(f.grantKey.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	centralFiles["grant-public.pem"] = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})
	maintenanceCA, maintenanceKey := paseoTestCert(t, nil, nil, "maintenance-ca", 0)
	centralFiles["maintenance.crt"], centralFiles["maintenance.key"] = paseoTestCert(t, maintenanceCA, maintenanceKey, "fixture-central", x509.ExtKeyUsageServerAuth)
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(maintenanceCA) {
		t.Fatal("invalid fixture maintenance CA")
	}
	writeMount := func(dir string, files map[string][]byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), dir)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(path, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	programVolume := network + "-programs"
	docker("volume", "create", programVolume)
	t.Cleanup(func() { cleanDocker("volume", "rm", programVolume) })
	programs := "type=volume,src=" + programVolume + ",dst=/opt/agents"
	// OMP's export entrypoint supplies the same tree mounted by the image volume in K8s.
	docker("run", "--rm", "--pull=never", "--read-only", "--network", "none", "--mount", programs, codexImage, "/opt/agents/codex")
	docker("run", "--rm", "--pull=never", "--read-only", "--network", "none", "--mount", programs, ompImage, "/opt/agents/omp")
	rawCatalog, err := os.ReadFile("../../native/codex/defaults/model-catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rawCatalog, &catalog); err != nil || len(catalog.Models) == 0 {
		t.Fatalf("fixture catalog: %v", err)
	}
	catalog.Models = catalog.Models[:1]
	catalog.Models[0]["slug"] = "ap-remote-smoke"
	catalogBytes, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	codexProjection := writeMount("codex-config", map[string][]byte{
		"config.toml":        []byte("model = \"ap-remote-smoke\"\nmodel_catalog_json = \"/etc/codex-config/model-catalog.json\"\n"),
		"model-catalog.json": catalogBytes,
	})
	ompConfig := []byte(`{"setupVersion":2,"enabledModels":["offline/native"],"modelRoles":{"default":"offline/native"}}`)
	ompModels := []byte(`{"providers":{"offline":{"api":"openai-completions","baseUrl":"http://127.0.0.1:1","apiKey":"synthetic-offline","models":[{"id":"native","name":"Offline","input":["text"],"contextWindow":40000,"maxTokens":2048,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}]}}}`)
	ompProjection := writeMount("omp-config", map[string][]byte{"config.yml": ompConfig, "models.yml": ompModels})
	startResident := func(id, uid, serverID, identitySecret string) string {
		t.Helper()
		linkSecret, err := f.cs.CoreV1().Secrets(labNamespace).Get(ctx, id+"-paseo-link", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		identity, err := f.cs.CoreV1().Secrets(labNamespace).Get(ctx, identitySecret, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		state := writeMount("state", identity.Data)
		linkTLS := writeMount("worker-tls", linkSecret.Data)
		token, err := f.kube.GetOrCreateIPCToken(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ipcMount := writeMount("ipc", map[string][]byte{"token": []byte(token), "maintenance-ca.crt": maintenanceCA})
		name := network + "-" + id
		docker("run", "--detach", "--pull=never", "--name", name, "--network", network,
			"--network-alias", paseo.ServiceDNS(id, labNamespace),
			"-p", "127.0.0.1::4600", "--mount", programs+",readonly",
			"--mount", "type=bind,src="+codexProjection+",dst=/etc/codex-config,readonly",
			"--mount", "type=bind,src="+ompProjection+",dst=/etc/omp-config,readonly",
			"--mount", "type=bind,src="+ipcMount+",dst=/etc/ipc,readonly",
			"--mount", "type=bind,src="+state+",dst="+paseo.IdentityHome,
			"--mount", "type=bind,src="+filepath.Join(state, paseo.IdentityFilename)+",dst="+paseo.IdentityPath+",readonly",
			"--mount", "type=bind,src="+linkTLS+",dst=/etc/paseo-link,readonly",
			"-e", "PASEO_LINK_VERSION=remote-v1", "-e", "POD_UID="+uid,
			"-e", "PASEO_WORKER_ID="+id, "-e", "PASEO_EXPECTED_SERVER_ID="+serverID,
			"-e", "PASEO_INIT_SERVER_ID=1", "-e", "IPC_TOKEN_FILE=/etc/ipc/token",
			"-e", "PASEO_MAINTENANCE_URL=https://fixture-central:6771",
			"-e", "PASEO_MAINTENANCE_CA_FILE=/etc/ipc/maintenance-ca.crt", residentImage)
		t.Cleanup(func() { removeContainer(name) })
		return docker("port", name, "4600/tcp")
	}
	ipcA := startResident(labWorkerA, podUID, refs.PaseoServerID, refs.IdentitySecret)
	ipcB := startResident(labWorkerB, "fixture-writer-b", refsB.PaseoServerID, refsB.IdentitySecret)
	centralTLS := writeMount("central-tls", centralFiles)
	centralArgs := []string{"run", "--detach", "--pull=never", "--name", central, "--network", network,
		"--network-alias", "fixture-central",
		"-p", "127.0.0.1::6767", "-p", "127.0.0.1::6771",
		"--mount", "type=bind,src=" + centralTLS + ",dst=/etc/paseo-central,readonly",
		"-e", "PASEO_CONTROL_PLANE_URL=https://" + net.JoinHostPort(cpHost, port)}
	centralArgs = append(centralArgs, cpRoute...)
	docker(append(centralArgs, centralImage)...)
	t.Cleanup(func() { removeContainer(central) })
	address := docker("port", central, "6767/tcp")
	handler, err := httpapi.NewPaseoVhostHandler(httpapi.PaseoVhost{Namespace: labNamespace, DomainSuffix: labSuffix, CentralAddress: address,
		Route: func(ctx context.Context, id string) (string, bool, error) {
			return controlplane.PaseoVhostRoute(ctx, f.env, labNamespace, labSuffix, id, true)
		}})
	if err != nil {
		t.Fatal(err)
	}
	vhost := httptest.NewServer(handler)
	defer vhost.Close()
	connect := func(host, origin, password, serverID string) error {
		config, err := websocket.NewConfig("ws://"+host+"/ws", origin)
		if err != nil {
			return err
		}
		dial := net.Dialer{Timeout: time.Second}
		conn, err := dial.DialContext(ctx, "tcp", vhost.Listener.Addr().String())
		if err != nil {
			return err
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			return err
		}
		ws, err := websocket.NewClient(config, conn)
		if err != nil {
			return err
		}
		defer ws.Close()
		if err := websocket.JSON.Send(ws, map[string]any{
			"type": "hello", "clientId": "ap-image-fixture", "clientType": "cli", "protocolVersion": 1,
			"auth": map[string]string{"kind": "password", "password": password},
		}); err != nil {
			return err
		}
		for {
			var frame struct {
				Type    string
				Message struct {
					Type    string
					Payload struct {
						Status   string
						ServerID string `json:"serverId"`
					}
				}
			}
			if err := websocket.JSON.Receive(ws, &frame); err != nil {
				return err
			}
			if frame.Type == "session" && frame.Message.Type == "status" && frame.Message.Payload.Status == "server_info" {
				if frame.Message.Payload.ServerID != serverID {
					return fmt.Errorf("server identity differs")
				}
				return nil
			}
		}
	}
	waitFor := func(description string, check func() error) {
		t.Helper()
		var lastErr error
		for until := time.Now().Add(45 * time.Second); time.Now().Before(until); {
			if lastErr = check(); lastErr == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s: %v (%v)", description, lastErr, ctx.Err())
			case <-time.After(500 * time.Millisecond):
			}
		}
		t.Fatalf("%s: %v", description, lastErr)
	}
	// Ask CP to sign through its assembly path before there is a public session.
	ipc := &maintenanceIPCNote{}
	runtime := controlplane.NewPaseoMaintenanceRuntime(f.link, ipc)
	unlock := f.env.Lock(labWorkerA)
	_, err = runtime.Call(ctx, labWorkerA, "mcp/apply", map[string]any{"reload": true})
	unlock()
	if err != nil || ipc.uid != podUID || ipc.token == "" {
		t.Fatalf("authorize maintenance for current resident: %v", err)
	}
	maintenanceAddress := docker("port", central, "6771/tcp")
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: caPool, ServerName: "fixture-central", MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	const requestID = "fixture-maintenance"
	checkMaintenance := func(token string, status int) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+maintenanceAddress+"/internal/paseo/v1/maintenance",
			bytes.NewBufferString(`{"type":"fetch_agents_request","requestId":"`+requestID+`"}`))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			return fmt.Errorf("maintenance status %d, want %d", resp.StatusCode, status)
		}
		if status == http.StatusOK {
			var result struct {
				RequestID string            `json:"requestId"`
				Entries   []json.RawMessage `json:"entries"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&result); err != nil {
				return err
			}
			if result.RequestID != requestID || result.Entries == nil || len(result.Entries) != 0 {
				return fmt.Errorf("maintenance did not read the empty resident agent store")
			}
		}
		return nil
	}
	waitFor("private maintenance without any owner session", func() error { return checkMaintenance(ipc.token, http.StatusOK) })
	if err := checkMaintenance("invalid", http.StatusForbidden); err != nil {
		t.Fatal(err)
	}
	tokens, err := k8s.NewIPCTokenSource(f.kube)
	if err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(slog.Default(), tokens)
	for id, ipc := range map[string]string{labWorkerA: ipcA, labWorkerB: ipcB} {
		t.Cleanup(func() { _ = manager.Unregister(context.Background(), id) })
		register, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := manager.Register(register, id, ipc)
		cancel()
		if err != nil {
			t.Fatalf("register worker IPC for %s: %v", id, err)
		}
	}
	assembly := controlplane.NewPaseoMaintenanceRuntime(f.link, manager)
	hash := func(value []byte) string { return fmt.Sprintf("%x", sha256.Sum256(value)) }
	for _, operation := range []struct {
		method string
		params map[string]any
	}{
		{"agent/refresh-codex-catalog", map[string]any{"catalogSHA256": hash(catalogBytes)}},
		{"agent/refresh-omp-config", map[string]any{"configSHA256": hash(ompConfig), "modelsSHA256": hash(ompModels)}},
	} {
		unlock := f.env.Lock(labWorkerA)
		result, err := assembly.Call(ctx, labWorkerA, operation.method, operation.params)
		unlock()
		var reload struct {
			File, Discovery struct{ Status string }
		}
		if err != nil || json.Unmarshal(result, &reload) != nil || reload.File.Status != "succeeded" || reload.Discovery.Status != "succeeded" {
			t.Fatalf("%s via IPC and private Central returned %s: %v", operation.method, result, err)
		}
	}
	for _, provider := range []string{"codex", "omp"} {
		if _, err := manager.Call(ctx, labWorkerA, "plugins/list", map[string]string{"agent": provider}); err != nil {
			t.Fatalf("native %s plugin inventory: %v", provider, err)
		}
	}
	if _, err := manager.Call(ctx, labWorkerA, "mcp/inspect", map[string]any{"agents": []string{"codex", "omp"}}); err != nil {
		t.Fatalf("native MCP inspection: %v", err)
	}
	hostA := labWorkerA + "." + labSuffix
	for _, origin := range []string{"paseo://app", "https://" + hostA, "https://app.paseo.sh"} {
		waitFor("first resident accepts "+origin, func() error { return connect(hostA, origin, password, refs.PaseoServerID) })
	}
	waitFor("desktop Origin reaches the second resident", func() error {
		return connect(labWorkerB+"."+labSuffix, "paseo://app", passwordB, refsB.PaseoServerID)
	})
}
