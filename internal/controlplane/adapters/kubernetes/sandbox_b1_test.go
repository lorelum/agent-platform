package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSandboxB1PodRenderingSecretWhitelistAndTokenVerification(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("none pod has network=none label, no hostAliases, and strict TLS items whitelist", func(t *testing.T) {
		spec := validTestSandboxSpec(now)
		pod, err := renderSandboxPod("ap-sandbox", spec, now)
		if err != nil {
			t.Fatalf("render none Pod: %v", err)
		}
		if pod.Labels[LabelSandboxNetwork] != daemonv1.NetworkNone {
			t.Fatalf("network label = %q, want none", pod.Labels[LabelSandboxNetwork])
		}
		if len(pod.Spec.HostAliases) != 0 {
			t.Fatalf("none Pod must not set HostAliases: %+v", pod.Spec.HostAliases)
		}
		for _, env := range pod.Spec.Containers[0].Env {
			if env.Name == daemonv1.EnvNetwork {
				t.Fatalf("none Pod must not set %s", daemonv1.EnvNetwork)
			}
		}
		assertStrictTLSVolumeItems(t, pod)
	})

	t.Run("gateway-only pod sets label, hostAliases, AP_DAEMON_NETWORK, and strict TLS items whitelist", func(t *testing.T) {
		spec := validTestSandboxSpec(now)
		spec.Network = daemonv1.NetworkGatewayOnly
		spec.GatewayClusterIP = "10.96.0.82"
		pod, err := renderSandboxPod("ap-sandbox", spec, now)
		if err != nil {
			t.Fatalf("render gateway-only Pod: %v", err)
		}
		if pod.Labels[LabelSandboxNetwork] != daemonv1.NetworkGatewayOnly {
			t.Fatalf("network label = %q, want gateway-only", pod.Labels[LabelSandboxNetwork])
		}
		if len(pod.Spec.HostAliases) != 1 || pod.Spec.HostAliases[0].IP != "10.96.0.82" ||
			len(pod.Spec.HostAliases[0].Hostnames) != 1 || pod.Spec.HostAliases[0].Hostnames[0] != daemonv1.GatewayExecHostname {
			t.Fatalf("unexpected HostAliases: %+v", pod.Spec.HostAliases)
		}
		foundNetEnv := false
		for _, env := range pod.Spec.Containers[0].Env {
			if env.Name == daemonv1.EnvNetwork && env.Value == daemonv1.NetworkGatewayOnly {
				foundNetEnv = true
			}
			if env.Name == daemonv1.EnvChildGatewayToken || env.Name == daemonv1.EnvChildGatewayURL {
				t.Fatalf("Pod spec must never embed gateway credentials in container env: %s", env.Name)
			}
		}
		if !foundNetEnv {
			t.Fatalf("gateway-only Pod missing %s=gateway-only", daemonv1.EnvNetwork)
		}
		assertStrictTLSVolumeItems(t, pod)

		// Invalid combinations fail closed.
		badSpec := validTestSandboxSpec(now)
		badSpec.Network = daemonv1.NetworkGatewayOnly
		badSpec.GatewayClusterIP = ""
		if _, err := renderSandboxPod("ap-sandbox", badSpec, now); err == nil {
			t.Fatal("gateway-only Pod without GatewayClusterIP must fail closed")
		}
		badNone := validTestSandboxSpec(now)
		badNone.Network = daemonv1.NetworkNone
		badNone.GatewayClusterIP = "10.96.0.82"
		if _, err := renderSandboxPod("ap-sandbox", badNone, now); err == nil {
			t.Fatal("none Pod with GatewayClusterIP must fail closed")
		}
	})

	for _, tc := range []struct{ mode, ip string }{{daemonv1.NetworkInternet, ""}, {daemonv1.NetworkInternetGateway, "203.0.113.82"}} {
		t.Run(tc.mode, func(t *testing.T) {
			spec := validTestSandboxSpec(now)
			spec.Network = tc.mode
			spec.GatewayClusterIP = tc.ip
			pod, err := renderSandboxPod("ap-sandbox", spec, now)
			if err != nil {
				t.Fatal(err)
			}
			if pod.Labels[LabelSandboxNetwork] != tc.mode {
				t.Fatalf("wrong policy selector %v", pod.Labels)
			}
			assertStrictTLSVolumeItems(t, pod)
			aliases := pod.Spec.HostAliases
			if tc.ip == "" && len(aliases) != 0 || tc.ip != "" && (len(aliases) != 1 || aliases[0].IP != tc.ip || len(aliases[0].Hostnames) != 1 || aliases[0].Hostnames[0] != daemonv1.GatewayExecHostname) {
				t.Fatalf("wrong gateway aliases: %v", aliases)
			}
			var mode string
			for _, v := range pod.Spec.Containers[0].Env {
				if v.Name == daemonv1.EnvNetwork {
					mode = v.Value
				}
			}
			if mode != tc.mode {
				t.Fatalf("daemon network = %q", mode)
			}
			if tc.ip == "" {
				spec.GatewayClusterIP = "203.0.113.82"
			} else {
				spec.GatewayClusterIP = ""
			}
			if err := validateSandboxPod(spec, now); err == nil {
				t.Fatal("accepted inconsistent gateway IP")
			}
		})
	}

	t.Run("ReadSecretGatewayToken enforces original UID, labels, creationID, and SHA-256 digest", func(t *testing.T) {
		caSec, clientSec := makeSandboxTrustSecrets(t, "agent-platform", false)
		cs := fake.NewSimpleClientset(caSec, clientSec)
		adapter, err := newSandboxAdapter(cs, cs, "agent-platform", "ap-sandbox")
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.ConfigureSandboxTLS(context.Background(), SandboxTLSRefs{
			ServerCASecret: DefaultSandboxServerCASecret,
			ClientSecret:   DefaultSandboxClientSecret,
		}); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		cid := strings.Repeat("a", 32)
		secretToken := "secret-gateway-token-value-must-not-leak-in-errors"
		sum := sha256.Sum256([]byte(secretToken))
		wantSHA := hex.EncodeToString(sum[:])

		res := adapter.CreateSecret(ctx, testSandboxID, cid, time.Now().UTC().Add(30*time.Minute), secretToken)
		if res.Outcome != sandbox.OpSucceeded {
			t.Fatalf("CreateSecret = %+v", res)
		}
		// Fake clientset does not populate UID automatically; assign deterministic UID.
		sec, err := cs.CoreV1().Secrets("ap-sandbox").Get(ctx, res.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		sec.UID = types.UID("sec-uid-orig")
		if _, err := cs.CoreV1().Secrets("ap-sandbox").Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}

		gotTok, err := adapter.ReadSecretGatewayToken(ctx, testSandboxID, "sec-uid-orig", cid, wantSHA)
		if err != nil || gotTok != secretToken {
			t.Fatalf("ReadSecretGatewayToken valid = %q err=%v", gotTok, err)
		}
		// Wrong UID, wrong creationID, wrong digest all fail with sandbox.ErrRuntimeSecretInvalid and never echo token.
		for name, call := range map[string]func() (string, error){
			"wrong UID": func() (string, error) {
				return adapter.ReadSecretGatewayToken(ctx, testSandboxID, "sec-uid-other", cid, wantSHA)
			},
			"wrong creationID": func() (string, error) {
				return adapter.ReadSecretGatewayToken(ctx, testSandboxID, "sec-uid-orig", strings.Repeat("b", 32), wantSHA)
			},
			"wrong digest": func() (string, error) {
				return adapter.ReadSecretGatewayToken(ctx, testSandboxID, "sec-uid-orig", cid, strings.Repeat("0", 64))
			},
		} {
			if _, err := call(); !errors.Is(err, sandbox.ErrRuntimeSecretInvalid) || strings.Contains(err.Error(), secretToken) {
				t.Fatalf("%s: err=%v, want sandbox.ErrRuntimeSecretInvalid without leaking token", name, err)
			}
		}
		// Tampered ownership label rejected.
		sec.Labels[LabelSandboxID] = "tampered"
		_, _ = cs.CoreV1().Secrets("ap-sandbox").Update(ctx, sec, metav1.UpdateOptions{})
		if _, err := adapter.ReadSecretGatewayToken(ctx, testSandboxID, "sec-uid-orig", cid, wantSHA); !errors.Is(err, sandbox.ErrRuntimeSecretInvalid) {
			t.Fatalf("tampered label err=%v, want sandbox.ErrRuntimeSecretInvalid", err)
		}
	})
}

func assertStrictTLSVolumeItems(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	for _, v := range pod.Spec.Volumes {
		if v.Name != "tls" {
			continue
		}
		if v.Secret == nil {
			t.Fatal("tls volume missing Secret source")
		}
		if len(v.Secret.Items) != 3 {
			t.Fatalf("tls volume must strictly whitelist 3 TLS items, got %+v", v.Secret.Items)
		}
		want := map[string]bool{
			daemonv1.TLSCertFile:     true,
			daemonv1.TLSKeyFile:      true,
			daemonv1.TLSClientCAFile: true,
		}
		for _, item := range v.Secret.Items {
			if !want[item.Key] || item.Key != item.Path {
				t.Fatalf("unexpected tls volume item: %+v", item)
			}
			delete(want, item.Key)
		}
		if len(want) != 0 {
			t.Fatalf("tls volume missing required items: %v", want)
		}
		return
	}
	t.Fatal("tls volume not found")
}

func TestSandboxB1ReadyCapabilityNegotiationAndPerExecMTLSHeaders(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	deadline := now.Add(30 * time.Minute)
	sandboxID := testSandboxID
	podUID := testPodUID
	execID := "33333333-3333-4333-8333-333333333333"
	fp := "sha256:" + strings.Repeat("d", 64)

	echoHeaders := func(w http.ResponseWriter) {
		w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
		w.Header().Set(daemonv1.HeaderSandboxID, sandboxID)
		w.Header().Set(daemonv1.HeaderPodUID, podUID)
	}

	t.Run("old daemon omitting B1 fields is accepted for none and rejected for gateway-only", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(daemonv1.PathReady, func(w http.ResponseWriter, r *http.Request) {
			echoHeaders(w)
			w.Header().Set("Content-Type", "application/json")
			// Legacy A2-A5 payload without network / gatewayInjectionSupported fields.
			_, _ = w.Write([]byte(`{"protocolVersion":"v1","sandboxId":"` + sandboxID + `","podUid":"` + podUID + `","daemonVersion":"0.1.0","lifecycle":"running","deadlineAt":"` + daemonv1.FormatTimestamp(deadline) + `","idleTimeoutSeconds":300,"idleSince":"` + daemonv1.FormatTimestamp(now) + `","serverTime":"` + daemonv1.FormatTimestamp(now) + `","workRoot":"/work","workspacePreexisting":false,"activeOp":null}`))
		})
		adapter, closeSrv := newTestA4AdapterWithCustomDaemon(t, sandboxID, podUID, mux)
		defer closeSrv()

		if _, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
			SandboxID: sandboxID, PodUID: podUID, Network: daemonv1.NetworkNone, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
		}); err != nil {
			t.Fatalf("old daemon must stay compatible with network=none: %v", err)
		}
		if _, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
			SandboxID: sandboxID, PodUID: podUID, Network: daemonv1.NetworkGatewayOnly, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
		}); !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
			t.Fatalf("old daemon MUST be rejected for network=gateway-only, got %v", err)
		}
		for _, mode := range []string{daemonv1.NetworkInternet, daemonv1.NetworkInternetGateway} {
			if _, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
				SandboxID: sandboxID, PodUID: podUID, Network: mode, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
			}); !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
				t.Fatalf("old daemon MUST be rejected for network=%s, got %v", mode, err)
			}
		}
	})

	t.Run("internet and internet-gateway ready handshake requires exact network and injection bit", func(t *testing.T) {
		var reportedNet string
		var reportedInj bool
		var reportedLimit daemonv1.ExecTimeoutLimit
		mux := http.NewServeMux()
		mux.HandleFunc(daemonv1.PathReady, func(w http.ResponseWriter, r *http.Request) {
			echoHeaders(w)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(daemonv1.ReadyResponse{
				ProtocolVersion:           daemonv1.ProtocolVersion,
				SandboxID:                 sandboxID,
				PodUID:                    podUID,
				DaemonVersion:             "0.2.0",
				Lifecycle:                 daemonv1.LifecycleRunning,
				DeadlineAt:                daemonv1.FormatTimestamp(deadline),
				IdleTimeoutSeconds:        300,
				IdleSince:                 daemonv1.FormatTimestamp(now),
				ServerTime:                daemonv1.FormatTimestamp(now),
				WorkRoot:                  daemonv1.MountWorkRoot,
				Network:                   reportedNet,
				ExecMaxTimeoutSeconds:     reportedLimit,
				GatewayInjectionSupported: reportedInj,
			})
		})
		adapter, closeSrv := newTestA4AdapterWithCustomDaemon(t, sandboxID, podUID, mux)
		defer closeSrv()

		cases := []struct {
			wantNet string
			gotNet  string
			gotInj  bool
			limit   daemonv1.ExecTimeoutLimit
			wantOK  bool
		}{
			{daemonv1.NetworkInternet, daemonv1.NetworkInternet, false, 0, true},
			{daemonv1.NetworkInternet, daemonv1.NetworkInternet, false, 3600, true},
			{daemonv1.NetworkInternet, daemonv1.NetworkInternet, false, 25201, false},
			{daemonv1.NetworkInternet, daemonv1.NetworkInternet, true, 3600, false},
			{daemonv1.NetworkInternet, daemonv1.NetworkNone, false, 3600, false},
			{daemonv1.NetworkInternetGateway, daemonv1.NetworkInternetGateway, true, 0, true},
			{daemonv1.NetworkInternetGateway, daemonv1.NetworkInternetGateway, true, 25200, true},
			{daemonv1.NetworkInternetGateway, daemonv1.NetworkInternetGateway, false, 3600, false},
			{daemonv1.NetworkInternetGateway, daemonv1.NetworkGatewayOnly, true, 3600, false},
		}
		for _, tc := range cases {
			reportedNet, reportedInj, reportedLimit = tc.gotNet, tc.gotInj, tc.limit
			resp, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
				SandboxID: sandboxID, PodUID: podUID, Network: tc.wantNet, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
			})
			if tc.wantOK && err != nil {
				t.Fatalf("VerifyReady(want=%s, got=%s/%v limit=%d) unexpected err: %v", tc.wantNet, tc.gotNet, tc.gotInj, tc.limit, err)
			}
			if tc.wantOK && resp.ExecMaxTimeoutSeconds != tc.limit {
				t.Fatalf("%s: got limit %d, want %d", tc.wantNet, resp.ExecMaxTimeoutSeconds, tc.limit)
			}
			if !tc.wantOK && !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
				t.Fatalf("VerifyReady(want=%s, got=%s/%v limit=%d) err=%v, want sandbox.ErrRuntimeIdentityInvalid", tc.wantNet, tc.gotNet, tc.gotInj, tc.limit, err)
			}
		}
	})

	t.Run("new gateway-only daemon passes ready and receives mTLS gateway headers only on injectGateway=true", func(t *testing.T) {
		var gotURL, gotToken string
		mux := http.NewServeMux()
		mux.HandleFunc(daemonv1.PathReady, func(w http.ResponseWriter, r *http.Request) {
			echoHeaders(w)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(daemonv1.ReadyResponse{
				ProtocolVersion:           daemonv1.ProtocolVersion,
				SandboxID:                 sandboxID,
				PodUID:                    podUID,
				DaemonVersion:             "0.2.0",
				Lifecycle:                 daemonv1.LifecycleRunning,
				DeadlineAt:                daemonv1.FormatTimestamp(deadline),
				IdleTimeoutSeconds:        300,
				IdleSince:                 daemonv1.FormatTimestamp(now),
				ServerTime:                daemonv1.FormatTimestamp(now),
				WorkRoot:                  daemonv1.MountWorkRoot,
				WorkspacePreexisting:      false,
				Network:                   daemonv1.NetworkGatewayOnly,
				GatewayInjectionSupported: true,
			})
		})
		mux.HandleFunc(daemonv1.PathExecs, func(w http.ResponseWriter, r *http.Request) {
			echoHeaders(w)
			gotURL = r.Header.Get(daemonv1.HeaderGatewayURL)
			gotToken = r.Header.Get(daemonv1.HeaderGatewayToken)
			var req daemonv1.ExecRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(daemonv1.ExecState{
				ExecID:             req.ExecID,
				OpKey:              req.OpKey,
				RequestFingerprint: req.RequestFingerprint,
				Status:             daemonv1.ExecStatusRunning,
				Source:             daemonv1.SourceSandbox,
			})
		})
		adapter, closeSrv := newTestA4AdapterWithCustomDaemon(t, sandboxID, podUID, mux)
		defer closeSrv()

		if _, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
			SandboxID: sandboxID, PodUID: podUID, Network: daemonv1.NetworkGatewayOnly, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
		}); err != nil {
			t.Fatalf("gateway-only ready failed: %v", err)
		}
		if _, err := adapter.VerifyReady(context.Background(), sandbox.ReadyExpectation{
			SandboxID: sandboxID, PodUID: podUID, Network: daemonv1.NetworkNone, DeadlineAt: deadline, IdleTimeoutSeconds: 300,
		}); !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
			t.Fatalf("gateway-only daemon must be rejected for none expectation, got %v", err)
		}

		// Pre-dial failure if injectGateway=true without creds.
		_, _, err := adapter.SubmitExec(context.Background(), sandboxID, podUID, daemonv1.ExecRequest{
			ExecID: execID, OpKey: "op-nocreds", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work/workspace",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(deadline),
			InjectGateway:       true,
		}, nil)
		if !errors.Is(err, sandbox.ErrRuntimePreDialFailed) {
			t.Fatalf("missing creds must fail pre-dial, got %v", err)
		}

		// Valid injectGateway=true delivers mTLS headers.
		_, status, err := adapter.SubmitExec(context.Background(), sandboxID, podUID, daemonv1.ExecRequest{
			ExecID: execID, OpKey: "op-inj", RequestFingerprint: fp,
			Argv: []string{"true"}, Cwd: "/work/workspace",
			EffectiveDeadlineAt: daemonv1.FormatTimestamp(deadline),
			InjectGateway:       true,
		}, &sandbox.GatewayExecCredentials{URL: daemonv1.GatewayExecURL, Token: "ephemeral-sbx-tok"})
		if err != nil || status != http.StatusAccepted {
			t.Fatalf("SubmitExec injected failed: status=%d err=%v", status, err)
		}
		if gotURL != daemonv1.GatewayExecURL || gotToken != "ephemeral-sbx-tok" {
			t.Fatal("daemon received unexpected gateway credentials")
		}
	})
}
