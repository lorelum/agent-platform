package k8s_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestCentralPaseoDocker uses real Go admission, SQLite, the authenticated IPC
// Manager, stock SDK and two image processes. Only Kubernetes observation is
// driven by a client-go fake; this test does not read any kubeconfig.
func TestCentralPaseoDocker(t *testing.T) {
	root := os.Getenv("PASEO_LAB_DIR")
	if root == "" {
		t.Skip("set PASEO_LAB_DIR to preserve isolated test fixtures")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	resident, centralImage, stockClient := os.Getenv("PASEO_LAB_RESIDENT_IMAGE"), os.Getenv("PASEO_LAB_CENTRAL_IMAGE"), os.Getenv("PASEO_LAB_STOCK_CLIENT")
	if resident == "" || centralImage == "" || stockClient == "" {
		t.Fatal("set all PASEO_LAB_* image and SDK inputs")
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal("lab directory must not exist: ", err)
	}
	var err error
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	docker := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "docker", append([]string{"--context", "desktop-linux"}, args...)...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("docker %s: %w: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	mustDocker := func(args ...string) string {
		out, err := docker(args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	prefix := "paseo-link-lab-" + strings.ToLower(paseo.NewLeaseID()[:8])
	mustDocker("network", "create", prefix)
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 40*time.Second)
		defer done()
		for _, id := range []string{labWorkerA, labWorkerB, "central"} {
			logFile, err := os.OpenFile(filepath.Join(root, id+".log"), os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				t.Error(err)
				continue
			}
			cmd := exec.CommandContext(cleanup, "docker", "--context", "desktop-linux", "logs", prefix+"-"+id)
			cmd.Stdout, cmd.Stderr = logFile, logFile
			_ = cmd.Run()
			_ = logFile.Close()
		}
		for _, id := range []string{labWorkerA, labWorkerB, "central"} {
			_ = exec.CommandContext(cleanup, "docker", "--context", "desktop-linux", "stop", "-t", "8", prefix+"-"+id).Run()
			_ = exec.CommandContext(cleanup, "docker", "--context", "desktop-linux", "rm", prefix+"-"+id).Run()
		}
		_ = exec.CommandContext(cleanup, "docker", "--context", "desktop-linux", "network", "rm", prefix).Run()
	})
	write := func(dir, name string, data []byte) {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f := newPaseoFixture(t, nil, 8*time.Second, root)
	tokens, err := k8s.NewIPCTokenSource(f.kube)
	if err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(slog.Default(), tokens)
	f.configure(t, manager, 8*time.Second)
	defer manager.Unregister(context.Background(), labWorkerA)
	defer manager.Unregister(context.Background(), labWorkerB)
	passwords := map[string]string{}
	identities := map[string]string{}
	startWorker := func(id, uid, serverID string, init bool) string {
		purpose := "0"
		if init {
			purpose = "1"
		}
		dir := filepath.Join(root, id)
		env := []string{"PASEO_HOME=/root/.paseo", "PASEO_LINK_VERSION=central-v1", "POD_UID=" + uid, "PASEO_WORKER_ID=" + id,
			"PASEO_EXPECTED_SERVER_ID=" + serverID, "PASEO_INIT_SERVER_ID=" + purpose, "PASEO_PASSWORD=" + passwords[id],
			"IPC_TOKEN_FILE=/lab/secret/ipc", "PASEO_LINK_TLS_DIR=/lab/secret/link", "PASEO_HOSTNAMES=localhost," + id + "." + labSuffix}
		write(id, "worker.env", []byte(strings.Join(env, "\n")+"\n"))
		return mustDocker("run", "-d", "--name", prefix+"-"+id, "--network", prefix, "--network-alias", paseo.ServiceDNS(id, labNamespace),
			"--env-file", filepath.Join(dir, "worker.env"), "--publish", "127.0.0.1::4600",
			"--mount", "type=bind,source="+filepath.Join(dir, "secret")+",target=/lab/secret,readonly",
			"--mount", "type=bind,source="+filepath.Join(dir, "home")+",target=/root/.paseo",
			"--mount", "type=bind,source="+filepath.Join(dir, "work")+",target=/workspace",
			resident)
	}
	awaitWorker := func(id string) error {
		address, err := docker("port", prefix+"-"+id, "4600/tcp")
		if err != nil {
			return err
		}
		bounded, done := context.WithTimeout(ctx, 35*time.Second)
		defer done()
		if err = manager.Register(bounded, id, address); err != nil {
			return err
		}
		var routeErr error
		for {
			_, central, err := f.link.VhostRoute(bounded, id)
			if central && err == nil {
				return nil
			}
			if bounded.Err() == nil {
				routeErr = err
			}
			select {
			case <-bounded.Done():
				status, _ := docker("exec", prefix+"-"+id, "supervisorctl", "status")
				return fmt.Errorf("worker %s link did not become ready: %w (supervisor status: %s; fixtures: %s)", id, routeErr, status, root)
			case <-time.After(120 * time.Millisecond):
			}
		}
	}
	for _, w := range []struct{ id, owner, uid string }{{labWorkerA, "owner-a", "pod-first-a"}, {labWorkerB, "owner-b", "pod-first-b"}} {
		refs, password := f.create(t, w.id, w.owner, w.uid, "10.1.0.1", f.central)
		passwords[w.id], identities[w.id] = password, refs.PaseoServerID
		material, err := f.cs.CoreV1().Secrets(labNamespace).Get(ctx, w.id+"-paseo-link", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range material.Data {
			write(filepath.Join(w.id, "secret", "link"), name, data)
		}
		ipc, err := f.kube.GetOrCreateIPCToken(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(w.id, "secret"), "ipc", []byte(ipc))
		identity, err := f.cs.CoreV1().Secrets(labNamespace).Get(ctx, environment.PaseoIdentitySecretName(w.id), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(w.id, "home"), paseo.IdentityFilename, identity.Data[paseo.IdentityFilename])
		write(filepath.Join(w.id, "home"), "config.json", []byte(`{"version":1,"features":{"dictation":{"enabled":false}}}`))
		write(filepath.Join(w.id, "work"), "private.txt", []byte(w.id))
		write(filepath.Join(w.id, "work"), "paseo.json", []byte(`{"scripts":{"preview":{"type":"service","command":"python3 -m http.server \"$PASEO_PORT\" --bind 127.0.0.1"}}}`))
		startWorker(w.id, w.uid, refs.PaseoServerID, true)
		if err := awaitWorker(w.id); err != nil {
			t.Fatal(err)
		}
	}
	controlCA, controlCAKey := paseoTestCert(t, nil, nil, "control", 0)
	controlCert, controlKey := paseoTestCert(t, controlCA, controlCAKey, "host.docker.internal", x509.ExtKeyUsageServerAuth)
	centralCert, centralKey := paseoTestCert(t, f.clientCA, f.clientCAKey, "central", x509.ExtKeyUsageClientAuth)
	for name, data := range map[string][]byte{"tls.crt": centralCert, "tls.key": centralKey, "control-ca.crt": controlCA, "worker-ca.crt": f.workerCA} {
		write("central", name, data)
	}
	pair, err := tls.X509KeyPair(controlCert, controlKey)
	if err != nil {
		t.Fatal(err)
	}
	clients := x509.NewCertPool()
	clients.AppendCertsFromPEM(f.clientCA)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var renewUnavailable atomic.Bool
	privateAPI := httpapi.NewPaseoInternalHandler(f.link)
	cp := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if renewUnavailable.Load() && r.URL.Path == "/internal/paseo/v1/renew" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			result := httptest.NewRecorder()
			privateAPI.ServeHTTP(result, r)
			if result.Code >= 500 {
				slog.Warn("lab CP request failed", "path", r.URL.Path, "status", result.Code)
			}
			for key, values := range result.Header() {
				w.Header()[key] = values
			}
			w.WriteHeader(result.Code)
			_, _ = result.Body.WriteTo(w)
		}),
		TLSConfig:         &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 4 * time.Second,
	}
	go cp.ServeTLS(listener, "", "")
	defer cp.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	startCentral := func() {
		mustDocker("run", "-d", "--name", prefix+"-central", "--network", prefix, "--publish", "127.0.0.1::6767",
			"--env", "PASEO_CONTROL_PLANE_URL=https://host.docker.internal:"+port, "--env", "PASEO_WORKER_NAMESPACE="+labNamespace,
			"--env", "PASEO_WORKER_HOST_SUFFIX="+labSuffix, "--env", "PASEO_LEASE_REFRESH_MS=2000",
			"--mount", "type=bind,source="+filepath.Join(root, "central")+",target=/etc/paseo-central,readonly", centralImage)
	}
	startCentral()
	mustDocker("exec", prefix+"-central", "node", "-e", `
		const { readFileSync } = require('node:fs');
		const { request } = require('node:https');
		const tls = (name) => readFileSync('/etc/paseo-central/' + name);
		const req = request(new URL('/internal/paseo/v1/admit', process.env.PASEO_CONTROL_PLANE_URL), {
			method: 'POST', ca: tls('control-ca.crt'), cert: tls('tls.crt'), key: tls('tls.key'),
			signal: AbortSignal.timeout(3500),
		}, (res) => {
			res.resume();
			if (res.statusCode !== 400) throw new Error('expected private handler to reject an empty request: ' + res.statusCode);
		});
		req.end();
	`)
	// The Go vhost is exercised for every external request. Docker may
	// reassign a published ephemeral port when the central process restarts.
	var routerHandler atomic.Value
	updateCentralRoute := func() (string, error) {
		address, err := docker("port", prefix+"-central", "6767/tcp")
		if err != nil {
			return "", err
		}
		handler, err := httpapi.NewPaseoVhostHandler(httpapi.PaseoVhost{
			Namespace: labNamespace, DomainSuffix: labSuffix, CentralAddress: address, Route: f.link.VhostRoute,
		})
		if err == nil {
			routerHandler.Store(handler)
		}
		return address, err
	}
	centralAddress, err := updateCentralRoute()
	if err != nil {
		t.Fatal(err)
	}
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routerHandler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer router.Close()
	admin := http.NewServeMux()
	admin.HandleFunc("POST /disable-a", func(w http.ResponseWriter, r *http.Request) {
		owner, err := f.store.GetAccount(r.Context(), "owner-a")
		if err == nil {
			old := owner.Revision
			owner.Revision++
			owner.Enabled = false
			err = f.store.UpdateAccount(r.Context(), owner, old)
		}
		if err != nil {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	})
	admin.HandleFunc("POST /enable-a", func(w http.ResponseWriter, r *http.Request) {
		owner, err := f.store.GetAccount(r.Context(), "owner-a")
		if err == nil {
			old := owner.Revision
			owner.Revision++
			owner.Enabled = true
			err = f.store.UpdateAccount(r.Context(), owner, old)
		}
		if err != nil {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	})
	admin.HandleFunc("POST /pause-renewal", func(w http.ResponseWriter, r *http.Request) {
		renewUnavailable.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	admin.HandleFunc("POST /resume-renewal", func(w http.ResponseWriter, r *http.Request) {
		renewUnavailable.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})
	admin.HandleFunc("POST /restart-central", func(w http.ResponseWriter, r *http.Request) {
		if _, err := docker("restart", "-t", "5", prefix+"-central"); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		address, err := updateCentralRoute()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		t.Logf("central restart Docker port: %s -> %s", centralAddress, address)
		w.WriteHeader(http.StatusNoContent)
	})
	admin.HandleFunc("GET /local-preview", func(w http.ResponseWriter, r *http.Request) {
		hostname := r.URL.Query().Get("hostname")
		if !strings.HasSuffix(hostname, ".localhost") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := docker("exec", prefix+"-"+labWorkerA, "curl", "-fsS", "--max-time", "2",
			"-H", "Host: "+hostname+":6767", "http://127.0.0.1:6767/private.txt")
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, body)
	})
	lab := httptest.NewServer(admin)
	defer lab.Close()
	input, err := json.Marshal(map[string]any{"router": router.URL, "admin": lab.URL, "suffix": labSuffix, "passwords": passwords, "identities": identities, "stockClient": stockClient})
	if err != nil {
		t.Fatal(err)
	}
	write("", "sdk.json", input)
	script, err := filepath.Abs("../../../workers/resident/test/paseo-link-smoke.mjs")
	if err != nil {
		t.Fatal(err)
	}
	result, err := exec.CommandContext(ctx, "node", script, filepath.Join(root, "sdk.json")).CombinedOutput()
	if err != nil {
		t.Fatalf("stock SDK smoke failed: %v\n%s\nfixtures: %s", err, result, root)
	}
	t.Logf("%s\nfixtures: %s", result, root)
}
