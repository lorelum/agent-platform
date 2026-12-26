package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest/sandboxpki"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRenderSandboxPodPassesTemplateEnvAsBase64WithoutExpansion(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	spec := validTestSandboxSpec(now)
	spec.TemplateEnv = map[string]string{
		"FOO":    "literal-$(HOME)-bar",
		"CUSTOM": "/opt/tools/bin",
	}
	pod, err := renderSandboxPod("ap-sandbox", spec, now)
	if err != nil {
		t.Fatalf("renderSandboxPod: %v", err)
	}
	var encoded string
	for _, ev := range pod.Spec.Containers[0].Env {
		if ev.Name == "FOO" || ev.Name == "CUSTOM" {
			t.Fatalf("template env key %q must NOT be injected as raw container env var", ev.Name)
		}
		if ev.Name == daemonv1.EnvTemplateEnvB64 {
			encoded = ev.Value
		}
	}
	if encoded == "" {
		t.Fatalf("expected %s to be rendered on Pod container", daemonv1.EnvTemplateEnvB64)
	}
	decoded, err := daemonv1.DecodeTemplateEnvB64(encoded)
	if err != nil {
		t.Fatalf("DecodeTemplateEnvB64: %v", err)
	}
	if decoded["FOO"] != "literal-$(HOME)-bar" || decoded["CUSTOM"] != "/opt/tools/bin" {
		t.Fatalf("unexpected decoded template env: %+v", decoded)
	}
}

func TestSandboxAdapterA5ExecBudgetsAndLogSliceVerification(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "pod-uid-a5-1"
		execID    = "33333333-3333-4333-8333-333333333333"
		opKey     = "op-budget-1"
		fp        = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	fourMiB := bytes.Repeat([]byte("A"), int(daemonv1.LogMaxSliceBytes))
	fourMiBSum := sha256.Sum256(fourMiB)
	fourMiBHex := hex.EncodeToString(fourMiBSum[:])
	tamperDigest := false

	mux := http.NewServeMux()
	echoHeaders := func(w http.ResponseWriter) {
		w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
		w.Header().Set(daemonv1.HeaderSandboxID, sandboxID)
		w.Header().Set(daemonv1.HeaderPodUID, podUID)
	}

	mux.HandleFunc(daemonv1.PathExecs, func(w http.ResponseWriter, r *http.Request) {
		echoHeaders(w)
		if r.Method == http.MethodGet {
			started := daemonv1.FormatTimestamp(now)
			finished := daemonv1.FormatTimestamp(time.Now().UTC())
			exitZero := 0
			clean := true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(daemonv1.ExecListResponse{
				Items: []daemonv1.ExecState{{
					ExecID: execID, OpKey: opKey, RequestFingerprint: fp,
					Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
					ExitCode: &exitZero, ReapClean: &clean, StartedAt: &started, FinishedAt: &finished,
				}},
			})
			return
		}
		// Sleep 5.2s to prove SubmitExec uses its 10s budget, NOT the 5s control RPC timeout.
		select {
		case <-time.After(5200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		started := daemonv1.FormatTimestamp(time.Now().UTC())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(daemonv1.ExecState{
			ExecID: execID, OpKey: opKey, RequestFingerprint: fp,
			Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox,
			StartedAt: &started,
		})
	})

	mux.HandleFunc(daemonv1.ExecPath(execID), func(w http.ResponseWriter, r *http.Request) {
		echoHeaders(w)
		// When waitMs=30000 is requested, hold >10s (10.3s) to prove long-poll uses waitMs+headroom.
		if r.URL.Query().Get("waitMs") == "30000" {
			select {
			case <-time.After(10300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		started := daemonv1.FormatTimestamp(now)
		finished := daemonv1.FormatTimestamp(time.Now().UTC())
		exitZero := 0
		clean := true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(daemonv1.ExecState{
			ExecID: execID, OpKey: opKey, RequestFingerprint: fp,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &exitZero, ReapClean: &clean, StartedAt: &started, FinishedAt: &finished,
		})
	})

	mux.HandleFunc(daemonv1.ExecLogsPath(execID), func(w http.ResponseWriter, r *http.Request) {
		echoHeaders(w)
		w.Header().Set("Content-Type", daemonv1.ContentTypeOctetStream)
		w.Header().Set(daemonv1.HeaderStream, daemonv1.LogStreamStdout)
		w.Header().Set(daemonv1.HeaderOffset, "0")
		w.Header().Set(daemonv1.HeaderNextOffset, strconv.Itoa(len(fourMiB)))
		w.Header().Set(daemonv1.HeaderTotalBytes, strconv.Itoa(len(fourMiB)))
		w.Header().Set(daemonv1.HeaderEmittedBytes, strconv.Itoa(len(fourMiB)))
		w.Header().Set(daemonv1.HeaderTruncated, "false")
		w.Header().Set(daemonv1.HeaderEOF, "true")
		if tamperDigest {
			w.Header().Set(daemonv1.HeaderSliceSHA256, daemonv1.EmptyBytesSHA256)
		} else {
			w.Header().Set(daemonv1.HeaderSliceSHA256, fourMiBHex)
		}
		w.Header().Set(daemonv1.HeaderSource, daemonv1.SourceSandbox)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(fourMiB)
	})

	adapter, closeSrv := newTestA4AdapterWithCustomDaemon(t, sandboxID, podUID, mux)
	defer closeSrv()

	ctx := context.Background()

	// 1. Submit taking 5.2s (< 10s) must succeed (not cut off by 5s control timeout).
	st, status, err := adapter.SubmitExec(ctx, sandboxID, podUID, daemonv1.ExecRequest{
		ExecID: execID, OpKey: opKey, RequestFingerprint: fp,
		Argv: []string{"true"}, Cwd: "/work/workspace",
		EffectiveDeadlineAt: daemonv1.FormatTimestamp(now.Add(5 * time.Minute)),
	}, nil)
	if err != nil || status != http.StatusAccepted || st.Status != daemonv1.ExecStatusRunning {
		t.Fatalf("SubmitExec >5s failed: st=%+v status=%d err=%v", st, status, err)
	}

	// 2. GetExec with waitMs=30000 waiting >10s (10.3s) must succeed.
	got, err := adapter.GetExec(ctx, sandboxID, podUID, execID, 30000, false)
	if err != nil || got.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("GetExec waitMs=30000 >10s failed: got=%+v err=%v", got, err)
	}

	// 2b. ListExecs fetches internal batch metadata snapshot in one RPC.
	items, err := adapter.ListExecs(ctx, sandboxID, podUID, true)
	if err != nil || len(items) != 1 || items[0].ExecID != execID || items[0].Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("ListExecs failed: items=%+v err=%v", items, err)
	}

	// 3. ReadExecLogs fetches full 4 MiB binary slice and verifies SHA-256.
	slice, err := adapter.ReadExecLogs(ctx, sandboxID, podUID, execID, daemonv1.LogStreamStdout, 0, daemonv1.LogMaxSliceBytes)
	if err != nil || len(slice.Data) != int(daemonv1.LogMaxSliceBytes) || slice.SliceSHA256 != fourMiBHex || !slice.EOF {
		t.Fatalf("ReadExecLogs 4 MiB failed: len=%d sha=%s eof=%v err=%v", len(slice.Data), slice.SliceSHA256, slice.EOF, err)
	}

	// 4. Tampered digest fails closed with sandbox.ErrRuntimeIdentityInvalid.
	tamperDigest = true
	if _, err := adapter.ReadExecLogs(ctx, sandboxID, podUID, execID, daemonv1.LogStreamStdout, 0, daemonv1.LogMaxSliceBytes); !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
		t.Fatalf("expected sandbox.ErrRuntimeIdentityInvalid on tampered slice digest, got %v", err)
	}
}

func TestSandboxLogSliceBodyLength(t *testing.T) {
	for _, tc := range []struct {
		body string
		size int64
	}{
		{"", 0}, {"x", 0}, {"ab", 3}, {"abcd", 3}, {"abc", 3},
	} {
		got, err := readLogSliceBody(bytes.NewBufferString(tc.body), tc.size)
		if int64(len(tc.body)) != tc.size {
			if !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
				t.Errorf("accepted %q for declared size %d: %v", tc.body, tc.size, err)
			}
		} else if err != nil || string(got) != tc.body {
			t.Errorf("read %q: got %q, %v", tc.body, got, err)
		}
	}
}

func newTestA4AdapterWithCustomDaemon(t *testing.T, sandboxID, podUID string, handler http.Handler) (*SandboxAdapter, func()) {
	t.Helper()
	ctx := context.Background()
	deadlineAt := time.Now().UTC().Add(30 * time.Minute)
	sSecret, cSecret := sandboxpki.TrustSecrets(t, "agents", false, 48*time.Hour, 48*time.Hour, 48*time.Hour)
	cs := fake.NewSimpleClientset(sSecret, cSecret)
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if sec.UID == "" {
			sec.UID = "sec-uid-a5"
		}
		return false, nil, nil
	})
	adapter, err := newSandboxAdapter(cs, cs, "agents", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(ctx, SandboxTLSRefs{
		ServerCASecret: sSecret.Name,
		ClientSecret:   cSecret.Name,
	}); err != nil {
		t.Fatal(err)
	}
	secRes := adapter.CreateSecret(ctx, sandboxID, "0123456789abcdef0123456789abcdef", deadlineAt, "")
	if secRes.Outcome != sandbox.OpSucceeded {
		t.Fatalf("create secret: %+v", secRes)
	}
	instSec, err := cs.CoreV1().Secrets("ap-sandbox").Get(ctx, secRes.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(instSec.Data[daemonv1.TLSCertFile], instSec.Data[daemonv1.TLSKeyFile])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(instSec.Data[daemonv1.TLSClientCAFile])
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(tls.NewListener(rawLn, tlsCfg)) }()
	adapter.daemonPortOverride = rawLn.Addr().(*net.TCPAddr).Port

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-" + sandboxID,
			Namespace: "ap-sandbox",
			UID:       types.UID(podUID),
			Labels:    SandboxOwnershipLabels(sandboxID),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}
	if _, err := cs.CoreV1().Pods("ap-sandbox").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return adapter, func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sCtx)
	}
}
