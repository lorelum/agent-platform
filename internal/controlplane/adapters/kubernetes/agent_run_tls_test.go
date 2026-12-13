package k8s

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"k8s.io/client-go/kubernetes/fake"
)

func TestAgentRunMissingReportVolume(t *testing.T) {
	c := &Client{clientset: fake.NewSimpleClientset(), namespace: "agents"}
	for _, refs := range []environment.K8sRefs{
		{},
		{VolumeClaims: map[string]string{"omp-state": "missing"}},
	} {
		uid, err := c.AgentRunVolumeUID(t.Context(), "worker", refs)
		if uid != "" || err != nil {
			t.Fatalf("missing optional report volume = %q, %v", uid, err)
		}
	}
}

func TestAgentRunTransportAuthenticatesWorkerAndCP(t *testing.T) {
	root := makeBridgeCertificate(t, "worker-root", nil)
	roots := x509.NewCertPool()
	roots.AddCert(root.cert)
	trust := &bridgeTrust{issuer: root.cert, signer: root.key, workerRoots: roots}
	const uid = "worker-pod"
	const dns = "worker.agents.svc.cluster.local"
	load := func(certUID string) tls.Certificate {
		t.Helper()
		data, err := trust.issue(certUID, dns, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		cert, err := tls.X509KeyPair(data[bridgeCertKey], data[bridgePrivateKey])
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	worker := load(uid)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasBridgeIdentity(r.TLS.PeerCertificates[0], wire.RunIdentity, x509.ExtKeyUsageClientAuth) {
			http.Error(w, "client is not CP Run", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{worker}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
	server.StartTLS()
	defer server.Close()
	dials := 0
	c := &Client{bridge: trust, bridgeDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		dials++
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	differentLeaf := load(uid)
	for _, tc := range []struct {
		name, uid, dns string
		leaf           *x509.Certificate
		wantErr        error
	}{
		{"correct target", uid, dns, worker.Leaf, nil},
		{"wrong DNS", uid, "other.agents.svc.cluster.local", worker.Leaf, x509.HostnameError{}},
		{"wrong Pod UID", "replaced-pod", dns, worker.Leaf, errBridgePodChanged},
		{"different leaf for same Pod", uid, dns, differentLeaf.Leaf, errBridgePodChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+tc.dns+wire.Path, nil)
			if err != nil {
				t.Fatal(err)
			}
			before := dials
			transport := c.runTransport(tc.uid, tc.dns, tc.leaf)
			defer transport.CloseIdleConnections()
			resp, err := transport.RoundTrip(req)
			if tc.wantErr != nil {
				if resp != nil {
					resp.Body.Close()
				}
				if _, ok := tc.wantErr.(x509.HostnameError); ok {
					if _, ok := errors.AsType[x509.HostnameError](err); !ok {
						t.Fatalf("want DNS mismatch, got %v", err)
					}
				} else if !errors.Is(err, tc.wantErr) {
					t.Fatalf("transport error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("CP Run certificate rejected with HTTP %d", resp.StatusCode)
			}
			start, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err = transport.RoundTrip(start)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || dials-before != 1 {
				t.Fatalf("Start did not reuse the authenticated preflight connection: HTTP %d, %d dials", resp.StatusCode, dials-before)
			}
		})
	}
}
