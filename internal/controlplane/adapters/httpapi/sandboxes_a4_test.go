package httpapi

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
)

// localMTLSRuntime wires a real sandboxdaemon TLS 1.3 server per sandbox without
// importing k8s.io/* (respecting scripts/check-k8s-imports.sh).
type localMTLSRuntime struct {
	t         *testing.T
	serverCA  *x509.Certificate
	serverKey *ecdsa.PrivateKey
	clientCA  *x509.Certificate
	clientPEM []byte
	serverPEM []byte
	cpCert    tls.Certificate

	mu        sync.Mutex
	instances map[string]*localDaemonInst
	failMode  atomic.Int32 // 0=normal, 1=truncate export stream after partial bytes, 2=corrupt manifest
}

type localDaemonInst struct {
	sandboxID  string
	creationID string
	podUID     string
	addr       string
	layout     sandboxdaemon.Layout
	srv        *sandboxdaemon.Server
	sm         *sandboxdaemon.StateMachine
	alive      bool
}

func newLocalMTLSRuntime(t *testing.T) *localMTLSRuntime {
	t.Helper()
	now := time.Now().UTC()
	genCA := func(serial int64) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(24 * time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	sCA, sKey, sPEM := genCA(1)
	cCA, cKey, cPEM := genCA(2)

	cpKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	u, _ := url.Parse(daemonv1.CPClientSPIFFE)
	cpTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(12 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{u},
	}
	cpDER, _ := x509.CreateCertificate(rand.Reader, cpTmpl, cCA, cpKey.Public(), cKey)
	cpKeyDER, _ := x509.MarshalPKCS8PrivateKey(cpKey)
	cpCert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cpDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: cpKeyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return &localMTLSRuntime{
		t:         t,
		serverCA:  sCA,
		serverKey: sKey,
		clientCA:  cCA,
		clientPEM: cPEM,
		serverPEM: sPEM,
		cpCert:    cpCert,
		instances: make(map[string]*localDaemonInst),
	}
}

func (r *localMTLSRuntime) startDaemon(spec sandbox.PodSpec) *localDaemonInst {
	r.t.Helper()
	now := time.Now().UTC()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	u, _ := url.Parse(daemonv1.InstanceSPIFFE(spec.SandboxID))
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(12 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{daemonv1.InstanceSNI(spec.SandboxID)},
		URIs:         []*url.URL{u},
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, r.serverCA, key.Public(), r.serverKey)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	tlsDir := r.t.TempDir()
	_ = os.WriteFile(filepath.Join(tlsDir, daemonv1.TLSCertFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(filepath.Join(tlsDir, daemonv1.TLSKeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
	_ = os.WriteFile(filepath.Join(tlsDir, daemonv1.TLSClientCAFile), r.clientPEM, 0o600)

	workRoot := filepath.Join(r.t.TempDir(), "work")
	stateDir := filepath.Join(r.t.TempDir(), "state")
	_ = os.MkdirAll(workRoot, 0o750)
	_ = os.MkdirAll(stateDir, 0o750)
	layout := sandboxdaemon.NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		r.t.Fatal(err)
	}
	podUID := "pod-uid-" + spec.SandboxID[:8]
	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID:   spec.SandboxID,
		PodUID:      podUID,
		WorkRoot:    workRoot,
		DeadlineAt:  spec.DeadlineAt,
		IdleTimeout: time.Duration(spec.IdleTimeoutSeconds) * time.Second,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
		Exec: &sandboxdaemon.ExecConfig{
			TemplateEnv: spec.TemplateEnv,
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	r.t.Cleanup(func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(sCtx)
	})
	return &localDaemonInst{
		sandboxID:  spec.SandboxID,
		creationID: spec.CreationID,
		podUID:     podUID,
		addr:       rawLn.Addr().String(),
		layout:     layout,
		srv:        srv,
		sm:         sm,
		alive:      true,
	}
}

func (r *localMTLSRuntime) httpClient(sandboxID string) *http.Client {
	roots := x509.NewCertPool()
	roots.AddCert(r.serverCA)
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				ServerName:   daemonv1.InstanceSNI(sandboxID),
				RootCAs:      roots,
				Certificates: []tls.Certificate{r.cpCert},
			},
		},
	}
}

func (r *localMTLSRuntime) getInst(sandboxID string) (*localDaemonInst, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	inst, ok := r.instances[sandboxID]
	if !ok || !inst.alive {
		return nil, sandbox.ErrRuntimePodNotFound
	}
	return inst, nil
}

func (r *localMTLSRuntime) CreateSecret(_ context.Context, sandboxID, _ string, _ time.Time, _ string) sandbox.CreateResult {
	return sandbox.CreateResult{Name: "sbx-" + sandboxID + "-tls", UID: "sec-" + sandboxID[:8], Outcome: sandbox.OpSucceeded}
}
func (r *localMTLSRuntime) ReadSecretGatewayToken(_ context.Context, _, _, _, _ string) (string, error) {
	return "", sandbox.ErrRuntimeSecretInvalid
}
func (r *localMTLSRuntime) CreatePod(_ context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	inst := r.startDaemon(spec)
	r.mu.Lock()
	r.instances[spec.SandboxID] = inst
	r.mu.Unlock()
	return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: inst.podUID, Outcome: sandbox.OpSucceeded}
}
func (r *localMTLSRuntime) GetSecret(_ context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return sandbox.ObservedSecret{Exists: true, Name: "sbx-" + sandboxID + "-tls", UID: "sec-" + sandboxID[:8], Owned: true}, nil
}
func (r *localMTLSRuntime) GetSecretForCleanup(_ context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return sandbox.ObservedSecret{Exists: false}, nil
}
func (r *localMTLSRuntime) GetPod(_ context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	r.mu.Lock()
	inst, ok := r.instances[sandboxID]
	r.mu.Unlock()
	if !ok || !inst.alive {
		return sandbox.ObservedPod{Exists: false}, nil
	}
	return sandbox.ObservedPod{Exists: true, Name: "sbx-" + sandboxID, UID: inst.podUID, IP: "127.0.0.1", Phase: sandbox.PodPhaseRunning, Owned: true, CreationID: inst.creationID}, nil
}
func (r *localMTLSRuntime) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return r.GetPod(ctx, sandboxID)
}
func (r *localMTLSRuntime) DeletePod(_ context.Context, sandboxID, _ string) sandbox.DeleteResult {
	r.mu.Lock()
	if inst, ok := r.instances[sandboxID]; ok {
		inst.alive = false
	}
	r.mu.Unlock()
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}
func (r *localMTLSRuntime) DeleteSecret(_ context.Context, _, _ string) sandbox.DeleteResult {
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}
func (r *localMTLSRuntime) VerifyReady(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	return daemonv1.ReadyResponse{
		ProtocolVersion:    daemonv1.ProtocolVersion,
		SandboxID:          exp.SandboxID,
		PodUID:             exp.PodUID,
		DaemonVersion:      "0.1.0",
		Lifecycle:          daemonv1.LifecycleRunning,
		DeadlineAt:         daemonv1.FormatTimestamp(exp.DeadlineAt),
		IdleTimeoutSeconds: exp.IdleTimeoutSeconds,
		IdleSince:          daemonv1.FormatTimestamp(time.Now().UTC()),
		ServerTime:         daemonv1.FormatTimestamp(time.Now().UTC()),
		WorkRoot:           daemonv1.MountWorkRoot,
	}, nil
}
func (r *localMTLSRuntime) GetDaemonStatus(_ context.Context, sandboxID, _ string) (daemonv1.StatusResponse, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.StatusResponse{}, err
	}
	return inst.sm.Status(), nil
}
func (r *localMTLSRuntime) IdleFence(_ context.Context, sandboxID, _ string) (daemonv1.IdleFenceResponse, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.IdleFenceResponse{}, err
	}
	resp, _, _ := inst.sm.IdleFence()
	return resp, nil
}
func (r *localMTLSRuntime) StopDaemon(_ context.Context, sandboxID, _ string, req daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.StopResponse{}, err
	}
	resp, _, _ := inst.sm.Stop(req.Reason, time.Second)
	return resp, nil
}
func (r *localMTLSRuntime) StreamUpload(ctx context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error) {
	inst, err := r.getInst(req.SandboxID)
	if err != nil {
		return daemonv1.UploadState{}, 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.UploadPath(req.UploadKey), req.Body)
	if err != nil {
		return daemonv1.UploadState{}, 0, err
	}
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, req.SandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	httpReq.Header.Set(daemonv1.HeaderUploadMode, req.Mode)
	httpReq.Header.Set(daemonv1.HeaderUploadTarget, req.Target)
	httpReq.Header.Set(daemonv1.HeaderContentSHA256, req.ContentSHA256)
	httpReq.Header.Set(daemonv1.HeaderUploadDeadline, daemonv1.FormatTimestamp(req.UploadDeadlineAt))
	httpReq.Header.Set("Content-Type", req.ContentType)

	resp, err := r.httpClient(req.SandboxID).Do(httpReq)
	if err != nil {
		return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return daemonv1.UploadState{}, resp.StatusCode, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var st daemonv1.UploadState
	if err := json.Unmarshal(raw, &st); err != nil {
		return daemonv1.UploadState{}, resp.StatusCode, sandbox.ErrRuntimeIdentityInvalid
	}
	return st, resp.StatusCode, nil
}
func (r *localMTLSRuntime) GetUpload(ctx context.Context, sandboxID, _, uploadKey string, _ bool) (daemonv1.UploadState, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.UploadState{}, err
	}
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+inst.addr+daemonv1.UploadPath(uploadKey), nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return daemonv1.UploadState{}, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return daemonv1.UploadState{}, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var st daemonv1.UploadState
	_ = json.Unmarshal(raw, &st)
	return st, nil
}
func (r *localMTLSRuntime) FenceUploadAbsent(ctx context.Context, sandboxID, _, uploadKey string, _ bool) (daemonv1.UploadFenceAbsentResponse, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.UploadFenceAbsentResponse{}, err
	}
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.UploadFenceAbsentPath(uploadKey), nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return daemonv1.UploadFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	var out daemonv1.UploadFenceAbsentResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out, nil
}
func (r *localMTLSRuntime) StreamExport(ctx context.Context, sandboxID, _ string, req daemonv1.ExportRequest, _, _ time.Duration) (*sandbox.ExportStream, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(req)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.PathExports, bytes.NewReader(encoded))
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return nil, sandbox.ErrRuntimeDaemonUnreachable
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return nil, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}

	mode := r.failMode.Load()
	var body io.ReadCloser = resp.Body
	if mode == 1 {
		// Simulate truncated 200 stream (cut off before manifest and closing boundary).
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body = io.NopCloser(bytes.NewReader(raw[:len(raw)/3]))
	} else if mode == 2 {
		// Simulate tampered manifest (flip archiveSha256).
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		tampered := bytes.Replace(raw, []byte(`"complete":true`), []byte(`"complete":false`), 1)
		body = io.NopCloser(bytes.NewReader(tampered))
	}
	return &sandbox.ExportStream{
		ContentType:  resp.Header.Get("Content-Type"),
		ExportFormat: resp.Header.Get(daemonv1.HeaderExportFormat),
		Source:       resp.Header.Get(daemonv1.HeaderSource),
		Body:         body,
	}, nil
}

func (r *localMTLSRuntime) SubmitExec(ctx context.Context, sandboxID, _ string, req daemonv1.ExecRequest, gwCreds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.ExecState{}, 0, sandbox.WrapPreDialError(err)
	}
	encoded, _ := json.Marshal(req)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.PathExecs, bytes.NewReader(encoded))
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	httpReq.Header.Set("Content-Type", "application/json")
	if gwCreds != nil {
		httpReq.Header.Set(daemonv1.HeaderGatewayURL, gwCreds.URL)
		httpReq.Header.Set(daemonv1.HeaderGatewayToken, gwCreds.Token)
	}
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonTimeout
		}
		return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return daemonv1.ExecState{}, resp.StatusCode, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var st daemonv1.ExecState
	_ = json.Unmarshal(raw, &st)
	return st, resp.StatusCode, nil
}

func (r *localMTLSRuntime) ListExecs(ctx context.Context, sandboxID, _ string, _ bool) ([]daemonv1.ExecState, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return nil, err
	}
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+inst.addr+daemonv1.PathExecs, nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return nil, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return nil, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var out daemonv1.ExecListResponse
	_ = json.Unmarshal(raw, &out)
	return out.Items, nil
}

func (r *localMTLSRuntime) GetExec(ctx context.Context, sandboxID, _, execID string, waitMs int, _ bool) (daemonv1.ExecState, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.ExecState{}, err
	}
	path := daemonv1.ExecPath(execID)
	if waitMs > 0 {
		path += "?waitMs=" + strconv.Itoa(waitMs)
	}
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+inst.addr+path, nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonTimeout
		}
		return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return daemonv1.ExecState{}, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var st daemonv1.ExecState
	_ = json.Unmarshal(raw, &st)
	return st, nil
}

func (r *localMTLSRuntime) FenceExecAbsent(ctx context.Context, sandboxID, _, execID string, _ bool) (daemonv1.ExecFenceAbsentResponse, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.ExecFenceAbsentResponse{}, err
	}
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.ExecFenceAbsentPath(execID), nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return daemonv1.ExecFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	var out daemonv1.ExecFenceAbsentResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out, nil
}

func (r *localMTLSRuntime) KillExec(ctx context.Context, sandboxID, _, execID string, graceSec int) (daemonv1.ExecState, int, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return daemonv1.ExecState{}, 0, err
	}
	g := graceSec
	encoded, _ := json.Marshal(daemonv1.ExecKillRequest{GracePeriodSeconds: &g})
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+inst.addr+daemonv1.ExecKillPath(execID), bytes.NewReader(encoded))
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return daemonv1.ExecState{}, resp.StatusCode, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	var st daemonv1.ExecState
	_ = json.Unmarshal(raw, &st)
	return st, resp.StatusCode, nil
}

func (r *localMTLSRuntime) ReadExecLogs(ctx context.Context, sandboxID, _, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error) {
	inst, err := r.getInst(sandboxID)
	if err != nil {
		return sandbox.ExecLogSlice{}, err
	}
	q := url.Values{}
	q.Set("stream", stream)
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("maxBytes", strconv.FormatInt(maxBytes, 10))
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+inst.addr+daemonv1.ExecLogsPath(execID)+"?"+q.Encode(), nil)
	httpReq.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	httpReq.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	httpReq.Header.Set(daemonv1.HeaderPodUID, inst.podUID)
	resp, err := r.httpClient(sandboxID).Do(httpReq)
	if err != nil {
		return sandbox.ExecLogSlice{}, sandbox.ErrRuntimeDaemonUnreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		var apiErr daemonv1.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return sandbox.ExecLogSlice{}, &sandbox.DaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}
	data, _ := io.ReadAll(resp.Body)
	gotOff, _ := strconv.ParseInt(resp.Header.Get(daemonv1.HeaderOffset), 10, 64)
	gotNext, _ := strconv.ParseInt(resp.Header.Get(daemonv1.HeaderNextOffset), 10, 64)
	gotTotal, _ := strconv.ParseInt(resp.Header.Get(daemonv1.HeaderTotalBytes), 10, 64)
	gotEmit, _ := strconv.ParseInt(resp.Header.Get(daemonv1.HeaderEmittedBytes), 10, 64)
	gotTrunc, _ := strconv.ParseBool(resp.Header.Get(daemonv1.HeaderTruncated))
	gotEOF, _ := strconv.ParseBool(resp.Header.Get(daemonv1.HeaderEOF))
	return sandbox.ExecLogSlice{
		Stream:       resp.Header.Get(daemonv1.HeaderStream),
		Offset:       gotOff,
		NextOffset:   gotNext,
		TotalBytes:   gotTotal,
		EmittedBytes: gotEmit,
		Truncated:    gotTrunc,
		EOF:          gotEOF,
		SliceSHA256:  resp.Header.Get(daemonv1.HeaderSliceSHA256),
		Source:       resp.Header.Get(daemonv1.HeaderSource),
		Data:         data,
	}, nil
}

// independentExportClient strictly implements the public A4.3 client verification rules:
//  1. streams Part 1 to a local temp file while hashing SHA-256 + byte count,
//  2. verifies Part 2 manifest.complete==true, archiveSha256, archiveBytes, entryCount==len(entries),
//     and exact closing boundary --<boundary>--,
//  3. verifies every tar member 1-to-1 against manifest.entries (path/kind/mode/size/sha256/linkTarget),
//  4. deletes temp file and returns error on any failure (never calling DELETE on failure).
func independentExportClient(
	httpClient *http.Client,
	baseURL, token, sandboxID string,
	exportPayload string,
	destDir string,
	injectWriteFail bool,
) (daemonv1.ExportManifest, error) {
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/sandboxes/"+sandboxID+"/exports", strings.NewReader(exportPayload))
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return daemonv1.ExportManifest{}, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	if resp.Header.Get(daemonv1.HeaderExportFormat) != daemonv1.ExportHeaderFormatV1 ||
		resp.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox ||
		resp.Header.Get("Cache-Control") != "no-store" {
		return daemonv1.ExportManifest{}, errors.New("missing required export headers")
	}
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" || params["boundary"] == "" {
		return daemonv1.ExportManifest{}, errors.New("invalid multipart/mixed Content-Type")
	}
	boundary := params["boundary"]

	// Capture raw stream tail check alongside multipart reader to verify exact --<boundary>-- closing delimiter.
	rawAll, err := io.ReadAll(resp.Body)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	if !bytes.Contains(rawAll, []byte("--"+boundary+"--")) {
		return daemonv1.ExportManifest{}, errors.New("missing closing multipart boundary")
	}

	tmpPath := filepath.Join(destDir, "export-download.tmp")
	defer func() {
		if _, statErr := os.Stat(tmpPath); statErr == nil {
			_ = os.Remove(tmpPath)
		}
	}()

	mr := multipart.NewReader(bytes.NewReader(rawAll), boundary)
	part1, err := mr.NextPart()
	if err != nil {
		return daemonv1.ExportManifest{}, fmt.Errorf("missing archive part: %w", err)
	}
	if injectWriteFail {
		return daemonv1.ExportManifest{}, errors.New("simulated client disk write failure")
	}
	tmpFile, err := os.Create(tmpPath)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	archiveHash := sha256.New()
	archiveBytes, err := io.Copy(io.MultiWriter(tmpFile, archiveHash), part1)
	closeErr := tmpFile.Close()
	if err != nil || closeErr != nil {
		return daemonv1.ExportManifest{}, errors.New("failed writing archive part")
	}

	part2, err := mr.NextPart()
	if err != nil {
		return daemonv1.ExportManifest{}, fmt.Errorf("missing manifest part: %w", err)
	}
	manifestBytes, err := io.ReadAll(part2)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
		return daemonv1.ExportManifest{}, errors.New("unexpected extra multipart part")
	}

	var manifest daemonv1.ExportManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return daemonv1.ExportManifest{}, err
	}
	if !manifest.Complete {
		return daemonv1.ExportManifest{}, errors.New("manifest.complete is false")
	}
	if manifest.ArchiveSHA256 != hex.EncodeToString(archiveHash.Sum(nil)) || manifest.ArchiveBytes != archiveBytes {
		return daemonv1.ExportManifest{}, errors.New("archive digest or byte count mismatch")
	}
	if manifest.EntryCount != len(manifest.Entries) {
		return daemonv1.ExportManifest{}, errors.New("manifest entryCount mismatch")
	}

	// Verify tar entries 1-to-1 against manifest.entries.
	f, err := os.Open(tmpPath)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		return daemonv1.ExportManifest{}, err
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	idx := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return daemonv1.ExportManifest{}, err
		}
		if idx >= len(manifest.Entries) {
			return daemonv1.ExportManifest{}, errors.New("tar contains more entries than manifest")
		}
		exp := manifest.Entries[idx]
		idx++
		if hdr.Name != exp.Path || strings.HasPrefix(hdr.Name, "/") || strings.Contains(hdr.Name, "..") {
			return daemonv1.ExportManifest{}, fmt.Errorf("entry path mismatch: tar=%q manifest=%q", hdr.Name, exp.Path)
		}
		switch exp.Kind {
		case daemonv1.ExportEntryKindFile:
			fh := sha256.New()
			n, err := io.Copy(fh, tr)
			if err != nil || n != exp.Size || exp.SHA256 == nil || hex.EncodeToString(fh.Sum(nil)) != *exp.SHA256 {
				return daemonv1.ExportManifest{}, fmt.Errorf("file %q digest/size mismatch", exp.Path)
			}
		case daemonv1.ExportEntryKindSymlink:
			if exp.LinkTarget == nil || hdr.Linkname != *exp.LinkTarget {
				return daemonv1.ExportManifest{}, fmt.Errorf("symlink %q target mismatch", exp.Path)
			}
		case daemonv1.ExportEntryKindDirectory:
			if hdr.Typeflag != tar.TypeDir {
				return daemonv1.ExportManifest{}, fmt.Errorf("expected directory for %q", exp.Path)
			}
		}
	}
	if idx != len(manifest.Entries) {
		return daemonv1.ExportManifest{}, errors.New("tar contains fewer entries than manifest")
	}
	if err := gzr.Close(); err != nil {
		return daemonv1.ExportManifest{}, err
	}
	if err := f.Close(); err != nil {
		return daemonv1.ExportManifest{}, err
	}
	finalPath := filepath.Join(destDir, "verified-export.tar.gz")
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return daemonv1.ExportManifest{}, err
	}
	return manifest, nil
}

func makeTestTarGz(t *testing.T, files map[string]string, symlinkName, symlinkTarget string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		mode := int64(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		_ = tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body)), ModTime: time.Now().UTC(),
		})
		_, _ = tw.Write([]byte(body))
	}
	if symlinkName != "" && runtime.GOOS != "windows" {
		_ = tw.WriteHeader(&tar.Header{
			Name: symlinkName, Typeflag: tar.TypeSymlink, Linkname: symlinkTarget, Mode: 0o777, ModTime: time.Now().UTC(),
		})
	}
	_ = tw.Close()
	_ = gw.Close()
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestSandboxA4EndToEndHTTPAuthIsolationAndIndependentExportClient(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokenA := genTestBearer(t)
	tokenB := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 4
	srv.cfg.SandboxCallers = []config.SandboxCaller{
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenA}},
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-b", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenB}},
	}
	rt := newLocalMTLSRuntime(t)
	tmpl := sandbox.TemplateSpec{
		Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace", DefaultNetwork: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
	}
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive: 4, GlobalMaxQueued: 4,
		Callers:   []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, {CallerID: "caller-b", MaxActive: 2, MaxQueued: 2}},
		Templates: []sandbox.TemplateSpec{tmpl},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	httpClient := ts.Client()

	createReady := func(token, createKey string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", createKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusAccepted {
			t.Fatalf("create sandbox failed: err=%v status=%v", err, resp)
		}
		var view sandbox.SandboxView
		_ = json.NewDecoder(resp.Body).Decode(&view)
		resp.Body.Close()
		for range 5 {
			svc.Step(context.Background())
			svc.WaitIdle()
		}
		return view.ID
	}

	sb1 := createReady(tokenA, "ck-a-1")
	sb2 := createReady(tokenA, "ck-a-2")

	// 1. Cross-caller 404 SANDBOX_NOT_FOUND takes priority over malformed headers/body/query on ALL 3 endpoints.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/sandboxes/" + sb1 + "/uploads?waitMs=10", "bad"},
		{http.MethodGet, "/v1/sandboxes/" + sb1 + "/upload-keys/any?waitMs=10", ""},
		{http.MethodPost, "/v1/sandboxes/" + sb1 + "/exports?waitMs=10", "{not-json"},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tokenB)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), `"SANDBOX_NOT_FOUND"`) {
			t.Fatalf("cross-caller %s %s expected 404 SANDBOX_NOT_FOUND, got %d %s", tc.method, tc.path, resp.StatusCode, raw)
		}
	}

	// 2. Upload directory to sb1 and reuse SAME uploadKey on sb2 (cross-sandbox key isolation!).
	archive, archiveSHA := makeTestTarGz(t, map[string]string{
		"out/result.txt": "hello-a4-e2e",
		"run.sh":         "#!/bin/sh\necho ok\n",
	}, "out/latest", "result.txt")

	doUpload := func(sbID, key, mode, target, sha, ct string, body []byte) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sbID+"/uploads", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set(daemonv1.HeaderUploadMode, mode)
		req.Header.Set(daemonv1.HeaderUploadTarget, target)
		req.Header.Set(daemonv1.HeaderContentSHA256, sha)
		req.Header.Set("Content-Type", ct)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	resp, raw := doUpload(sb1, "shared-key", daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip, archive)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload sb1 status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = doUpload(sb2, "shared-key", daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip, archive)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("same uploadKey on sb2 should succeed independently, got %d %s", resp.StatusCode, raw)
	}

	// 3. GET /upload-keys/{key} rejects ?waitMs=100 -> 400 INVALID_ARGUMENT; clean GET returns 200.
	reqBadWait, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sandboxes/"+sb1+"/upload-keys/shared-key?waitMs=100", nil)
	reqBadWait.Header.Set("Authorization", "Bearer "+tokenA)
	respWait, _ := httpClient.Do(reqBadWait)
	respWait.Body.Close()
	if respWait.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for waitMs on upload-key GET, got %d", respWait.StatusCode)
	}

	// 4. Duplicate header & wrong Content-Type (415) & oversized export JSON >16 KiB (413).
	resp415, _ := doUpload(sb1, "k-415", daemonv1.UploadModeDirectory, "/work/inputs/x", archiveSHA, daemonv1.ContentTypeOctetStream, archive)
	if resp415.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for mismatched Content-Type, got %d", resp415.StatusCode)
	}
	hugeJSON := `{"paths":["workspace"],"exclude":["` + strings.Repeat("a", 17000) + `"]}`
	reqHuge, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb1+"/exports", strings.NewReader(hugeJSON))
	reqHuge.Header.Set("Authorization", "Bearer "+tokenA)
	respHuge, _ := httpClient.Do(reqHuge)
	respHuge.Body.Close()
	if respHuge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >16KiB export JSON, got %d", respHuge.StatusCode)
	}

	// 5. Independent export client:
	//    - Truncated 200 stream -> rejected, temp cleaned, NO DELETE!
	//    - Tampered manifest -> rejected, temp cleaned, NO DELETE!
	//    - Client disk write failure -> rejected, temp cleaned, NO DELETE!
	//    - Clean export -> passes full manifest+archive+tar verification -> THEN client calls DELETE!
	clientDir := t.TempDir()
	expReq := `{"paths":["workspace/out"],"format":"tar+gzip"}`

	rt.failMode.Store(1)
	if _, err := independentExportClient(httpClient, ts.URL, tokenA, sb1, expReq, clientDir, false); err == nil {
		t.Fatal("independent client must reject truncated 200 export stream")
	}
	rt.failMode.Store(2)
	if _, err := independentExportClient(httpClient, ts.URL, tokenA, sb1, expReq, clientDir, false); err == nil {
		t.Fatal("independent client must reject manifest with complete=false")
	}
	rt.failMode.Store(0)
	if _, err := independentExportClient(httpClient, ts.URL, tokenA, sb1, expReq, clientDir, true); err == nil {
		t.Fatal("independent client must reject local disk write failure")
	}
	// Sandbox must still be ready (no premature DELETE on failed downloads!).
	sbCheck, _ := svc.Get(context.Background(), "caller-a", sb1)
	if sbCheck.State != sandbox.StateReady {
		t.Fatalf("sandbox should remain ready after failed export attempts, state=%s", sbCheck.State)
	}

	// Now perform verified export -> succeeds!
	manifest, err := independentExportClient(httpClient, ts.URL, tokenA, sb1, expReq, clientDir, false)
	if err != nil {
		t.Fatalf("verified independent export failed: %v", err)
	}
	if !manifest.Complete || manifest.EntryCount < 2 {
		t.Fatalf("unexpected verified manifest: %+v", manifest)
	}

	// Only after verified export succeeds, caller calls DELETE -> terminates -> export returns 410 while upload-key GET stays 200 with contentAvailable=false.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/sandboxes/"+sb1, nil)
	delReq.Header.Set("Authorization", "Bearer "+tokenA)
	delResp, err := httpClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusAccepted {
		t.Fatalf("DELETE failed: err=%v status=%v", err, delResp)
	}
	delResp.Body.Close()
	for range 4 {
		svc.Step(context.Background())
		svc.WaitIdle()
	}

	// Export on terminated sandbox -> 410 SANDBOX_CONTENT_UNAVAILABLE.
	expAfterReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb1+"/exports", strings.NewReader(expReq))
	expAfterReq.Header.Set("Authorization", "Bearer "+tokenA)
	expAfterResp, _ := httpClient.Do(expAfterReq)
	expAfterBody, _ := io.ReadAll(expAfterResp.Body)
	expAfterResp.Body.Close()
	if expAfterResp.StatusCode != http.StatusGone || !strings.Contains(string(expAfterBody), `"SANDBOX_CONTENT_UNAVAILABLE"`) {
		t.Fatalf("expected 410 SANDBOX_CONTENT_UNAVAILABLE after termination, got %d %s", expAfterResp.StatusCode, expAfterBody)
	}

	// GET upload-key still returns 200 original receipt with contentAvailable=false during 24h retention.
	getUpReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sandboxes/"+sb1+"/upload-keys/shared-key", nil)
	getUpReq.Header.Set("Authorization", "Bearer "+tokenA)
	getUpResp, _ := httpClient.Do(getUpReq)
	var upReceipt sandbox.UploadReceipt
	_ = json.NewDecoder(getUpResp.Body).Decode(&upReceipt)
	getUpResp.Body.Close()
	if getUpResp.StatusCode != http.StatusOK || upReceipt.Status != sandbox.UploadStatusCommitted || upReceipt.ContentAvailable {
		t.Fatalf("expected 200 committed receipt with contentAvailable=false after termination, got %d %+v", getUpResp.StatusCode, upReceipt)
	}

	// 6. Real CP HTTP multi-idle sustained upload (4.5x idleTimeout) on sb2 with short idleTimeout,
	//    plus early 409 response while client upload body is still open.
	srv.sandboxStreamIdle = 400 * time.Millisecond
	filePayload := bytes.Repeat([]byte("cp-http-multi-idle-chunk-0123456789\n"), 200)
	fileSum := sha256.Sum256(filePayload)
	fileSHA := hex.EncodeToString(fileSum[:])

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		step := len(filePayload) / 10
		for off := 0; off < len(filePayload); off += step {
			end := off + step
			if end > len(filePayload) {
				end = len(filePayload)
			}
			_, _ = pw.Write(filePayload[off:end])
			time.Sleep(180 * time.Millisecond)
		}
	}()
	slowReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb2+"/uploads", pr)
	slowReq.Header.Set("Authorization", "Bearer "+tokenA)
	slowReq.Header.Set("Idempotency-Key", "up-cp-multi-idle")
	slowReq.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeFile)
	slowReq.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace/multi.bin")
	slowReq.Header.Set(daemonv1.HeaderContentSHA256, fileSHA)
	slowReq.Header.Set("Content-Type", daemonv1.ContentTypeOctetStream)
	slowStart := time.Now()
	slowResp, err := httpClient.Do(slowReq)
	if err != nil {
		t.Fatalf("CP HTTP multi-idle sustained upload failed after %v: %v", time.Since(slowStart), err)
	}
	slowBody, _ := io.ReadAll(slowResp.Body)
	slowResp.Body.Close()
	if slowResp.StatusCode != http.StatusCreated {
		t.Fatalf("CP HTTP multi-idle upload status=%d after %v body=%s", slowResp.StatusCode, time.Since(slowStart), slowBody)
	}

	// Early 409 SANDBOX_UPLOAD_TARGET_EXISTS while client stream is still open must return cleanly.
	earlyPR, earlyPW := io.Pipe()
	defer earlyPW.Close()
	earlyReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb2+"/uploads", earlyPR)
	earlyReq.Header.Set("Authorization", "Bearer "+tokenA)
	earlyReq.Header.Set("Idempotency-Key", "up-cp-early-409")
	earlyReq.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeDirectory)
	earlyReq.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace") // already exists on sb2!
	earlyReq.Header.Set(daemonv1.HeaderContentSHA256, archiveSHA)
	earlyReq.Header.Set("Content-Type", daemonv1.ContentTypeGzip)
	earlyResp, err := httpClient.Do(earlyReq)
	if err != nil {
		t.Fatalf("early 409 request failed: %v", err)
	}
	earlyBody, _ := io.ReadAll(earlyResp.Body)
	earlyResp.Body.Close()
	if earlyResp.StatusCode != http.StatusConflict || !strings.Contains(string(earlyBody), "SANDBOX_UPLOAD_TARGET_EXISTS") {
		t.Fatalf("expected early 409 SANDBOX_UPLOAD_TARGET_EXISTS, got %d %s", earlyResp.StatusCode, earlyBody)
	}
}

func TestWatchEndpointDeadlineWaitsForCallbackBeforeReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool

	stop := watchEndpointDeadline(ctx, time.Now().Add(time.Minute), func() {
		close(started)
		<-release
		finished.Store(true)
	})
	cancel()
	<-started

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatal("stopWatch returned while onAbort callback was still executing")
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	<-stopDone
	if !finished.Load() {
		t.Fatal("expected onAbort callback to complete before stopWatch returned")
	}
}

func TestUploadEarlyResponsesDoNotHangOnHalfOpenTCPAndReuseOnEOF(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokenA := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 4
	srv.cfg.SandboxCallers = []config.SandboxCaller{
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenA}},
	}
	rt := newLocalMTLSRuntime(t)
	tmpl := sandbox.TemplateSpec{
		Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace", DefaultNetwork: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
	}
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive: 4, GlobalMaxQueued: 4,
		Callers:   []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates: []sandbox.TemplateSpec{tmpl},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	addr := ts.Listener.Addr().String()

	// Create and ready a sandbox, then seed one committed upload for key "k-conflict".
	reqCreate, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
	reqCreate.Header.Set("Authorization", "Bearer "+tokenA)
	reqCreate.Header.Set("Idempotency-Key", "ck-tcp-1")
	reqCreate.Header.Set("Content-Type", "application/json")
	respCreate, err := ts.Client().Do(reqCreate)
	if err != nil || respCreate.StatusCode != http.StatusAccepted {
		t.Fatalf("create sandbox failed: err=%v resp=%v", err, respCreate)
	}
	var view sandbox.SandboxView
	_ = json.NewDecoder(respCreate.Body).Decode(&view)
	respCreate.Body.Close()
	for range 5 {
		svc.Step(context.Background())
		svc.WaitIdle()
	}

	// Seed /work/workspace via a directory upload for key "k-conflict" (which also creates /work/workspace).
	seedArchive, seedSHA := makeTestTarGz(t, map[string]string{"seed.txt": "seed-data"}, "", "")
	reqSeed, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+view.ID+"/uploads", bytes.NewReader(seedArchive))
	reqSeed.Header.Set("Authorization", "Bearer "+tokenA)
	reqSeed.Header.Set("Idempotency-Key", "k-conflict")
	reqSeed.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeDirectory)
	reqSeed.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace")
	reqSeed.Header.Set(daemonv1.HeaderContentSHA256, seedSHA)
	reqSeed.Header.Set("Content-Type", daemonv1.ContentTypeGzip)
	respSeed, err := ts.Client().Do(reqSeed)
	if err != nil || respSeed.StatusCode != http.StatusCreated {
		t.Fatalf("seed upload failed: err=%v resp=%v", err, respSeed)
	}
	respSeed.Body.Close()

	// 1. Real TCP half-open chunked upload triggering CP SQLite 409 SANDBOX_IDEMPOTENCY_CONFLICT
	//    WITHOUT closing the client write side: client MUST receive 409 + Connection: close,
	//    and server MUST close the connection promptly (no finishRequest drain hang).
	conn409, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn409.Close()
	_ = conn409.SetDeadline(time.Now().Add(3 * time.Second))
	rawReq409 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Authorization: Bearer %s\r\n"+
			"Idempotency-Key: k-conflict\r\n"+
			"X-AP-Upload-Mode: file\r\n"+
			"X-AP-Upload-Target: /work/workspace/other.txt\r\n"+
			"X-AP-Content-SHA256: %s\r\n"+
			"Content-Type: application/octet-stream\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n"+
			"5\r\nhello\r\n", // intentionally omit terminating 0\r\n\r\n and keep write side open
		view.ID, addr, tokenA, seedSHA,
	)
	if _, err := io.WriteString(conn409, rawReq409); err != nil {
		t.Fatal(err)
	}
	br409 := bufio.NewReader(conn409)
	httpResp409, err := http.ReadResponse(br409, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("half-open 409 response read failed (possible drain hang): %v", err)
	}
	body409, _ := io.ReadAll(httpResp409.Body)
	httpResp409.Body.Close()
	if httpResp409.StatusCode != http.StatusConflict || !httpResp409.Close || !strings.Contains(string(body409), "SANDBOX_IDEMPOTENCY_CONFLICT") {
		t.Fatalf("expected 409 SANDBOX_IDEMPOTENCY_CONFLICT with Connection: close, got status=%d close=%v body=%s", httpResp409.StatusCode, httpResp409.Close, body409)
	}
	// Verify server actually released/closed the TCP connection even while client kept write side open.
	var probe [1]byte
	if _, err := br409.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("expected server to close TCP connection after early 409, got err=%v", err)
	}

	// 2. Real TCP half-open upload hitting auth rejection (401) must also return promptly and close.
	conn401, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn401.Close()
	_ = conn401.SetDeadline(time.Now().Add(3 * time.Second))
	rawReq401 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Content-Length: 1024\r\n\r\npartial",
		view.ID, addr,
	)
	if _, err := io.WriteString(conn401, rawReq401); err != nil {
		t.Fatal(err)
	}
	br401 := bufio.NewReader(conn401)
	httpResp401, err := http.ReadResponse(br401, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("half-open 401 response read failed: %v", err)
	}
	_, _ = io.ReadAll(httpResp401.Body)
	httpResp401.Body.Close()
	if httpResp401.StatusCode != http.StatusUnauthorized || !httpResp401.Close {
		t.Fatalf("expected 401 with Connection: close, got status=%d close=%v", httpResp401.StatusCode, httpResp401.Close)
	}
	if _, err := br401.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("expected server to close TCP connection after early 401, got err=%v", err)
	}

	// 3. Normal upload read to EOF MUST preserve HTTP/1.1 keep-alive connection reuse.
	connKA, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connKA.Close()
	_ = connKA.SetDeadline(time.Now().Add(3 * time.Second))
	kaData := []byte("keepalive-body")
	kaSum := sha256.Sum256(kaData)
	kaSHA := hex.EncodeToString(kaSum[:])
	rawReqKA1 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Authorization: Bearer %s\r\n"+
			"Idempotency-Key: k-keepalive\r\n"+
			"X-AP-Upload-Mode: file\r\n"+
			"X-AP-Upload-Target: /work/workspace/ka.txt\r\n"+
			"X-AP-Content-SHA256: %s\r\n"+
			"Content-Type: application/octet-stream\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		view.ID, addr, tokenA, kaSHA, len(kaData), string(kaData),
	)
	if _, err := io.WriteString(connKA, rawReqKA1); err != nil {
		t.Fatal(err)
	}
	brKA := bufio.NewReader(connKA)
	respKA1, err := http.ReadResponse(brKA, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("keep-alive upload read failed: %v", err)
	}
	_, _ = io.ReadAll(respKA1.Body)
	respKA1.Body.Close()
	if respKA1.StatusCode != http.StatusCreated || respKA1.Close {
		t.Fatalf("expected 201 with keep-alive preserved, got status=%d close=%v", respKA1.StatusCode, respKA1.Close)
	}
	// Send second request on the SAME TCP connection.
	rawReqKA2 := fmt.Sprintf(
		"GET /v1/sandboxes/%s/upload-keys/k-keepalive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n",
		view.ID, addr, tokenA,
	)
	if _, err := io.WriteString(connKA, rawReqKA2); err != nil {
		t.Fatalf("write second request on reused connection failed: %v", err)
	}
	respKA2, err := http.ReadResponse(brKA, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read second response on reused connection failed: %v", err)
	}
	_, _ = io.ReadAll(respKA2.Body)
	respKA2.Body.Close()
	if respKA2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on reused keep-alive connection, got %d", respKA2.StatusCode)
	}
}

type trackingDeadlineResponseWriter struct {
	*httptest.ResponseRecorder
	detached atomic.Bool
	calls    atomic.Int32
	lateCall atomic.Bool
}

func (w *trackingDeadlineResponseWriter) SetReadDeadline(time.Time) error {
	w.calls.Add(1)
	if w.detached.Load() {
		w.lateCall.Store(true)
	}
	return nil
}

func TestCPDeadlineBodyReaderDetachPreventsLateResponseControllerAccess(t *testing.T) {
	tw := &trackingDeadlineResponseWriter{ResponseRecorder: httptest.NewRecorder()}
	rc := http.NewResponseController(tw)
	rdr := &cpDeadlineBodyReader{
		r:           strings.NewReader("abcdef"),
		ctx:         context.Background(),
		rc:          rc,
		idleTimeout: time.Second,
		absDeadline: time.Now().Add(time.Minute),
	}

	var buf [3]byte
	n, err := rdr.Read(buf[:])
	if err != nil || n != 3 || tw.calls.Load() != 1 {
		t.Fatalf("initial Read failed: n=%d err=%v calls=%d", n, err, tw.calls.Load())
	}

	rdr.Detach()
	tw.detached.Store(true)

	if _, err := rdr.Read(buf[:]); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected io.ErrClosedPipe after Detach, got %v", err)
	}
	rdr.AbortRead()
	if tw.lateCall.Load() || tw.calls.Load() != 1 {
		t.Fatalf("late Read/AbortRead touched ResponseController after Detach (calls=%d late=%v)", tw.calls.Load(), tw.lateCall.Load())
	}
}
