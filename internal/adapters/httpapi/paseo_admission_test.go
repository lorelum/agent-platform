package httpapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestPaseoAdmissionRejectsLegacyCentral(t *testing.T) {
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	// The listener verifies the certificate chain before handing the request to HTTP.
	state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	handler := NewPaseoAdmissionHandler(nil)
	r := httptest.NewRequest(http.MethodPost, "/internal/paseo/v1/remote-admit", strings.NewReader(`{"mode":"online","host":"ctr-0123456789ab.example.test","password":"fixture"}`))
	r.TLS = state
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var refusal struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode admission refusal: %v", err)
	}
	if w.Code != http.StatusBadRequest || refusal.Code != "incompatible_admission_protocol" {
		t.Fatalf("legacy admission returned HTTP %d (%q)", w.Code, refusal.Code)
	}
}

func TestPaseoWorkerStateStreamPublishesRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	worker := &environment.Container{ID: "ctr-0123456789ab", Name: "stream-worker", Framework: "codex", Status: "running"}
	if err := createHTTPFixtureContainer(store, ctx, worker); err != nil {
		t.Fatal(err)
	}
	admission, err := controlplane.NewPaseoAdmission(ctx, server.lifecycle, store, &k8s.Client{}, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	handler := NewPaseoAdmissionHandler(admission)
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		handler.ServeHTTP(w, r)
	}))
	defer stream.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, stream.URL+"/internal/paseo/v1/worker-states", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := stream.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	assertState := func(want string) controlplane.PaseoWorkerSnapshot {
		t.Helper()
		var snapshot controlplane.PaseoWorkerSnapshot
		if err := decoder.Decode(&snapshot); err != nil || snapshot.Workers[worker.ID].State != want {
			t.Fatalf("Worker states = %v, want %s: %v", snapshot, want, err)
		}
		return snapshot
	}
	running := assertState("unknown")
	if err := server.lifecycle.Release(ctx, worker.ID); err != nil {
		t.Fatal(err)
	}
	released := assertState("released")
	if running.Version.Epoch == 0 || released.Version.Epoch != running.Version.Epoch ||
		released.Version.Sequence <= running.Version.Sequence ||
		released.Workers[worker.ID].Revision <= running.Workers[worker.ID].Revision {
		t.Fatalf("release did not advance the observation: running=%v released=%v", running, released)
	}
	restarted, err := controlplane.NewPaseoAdmission(ctx, server.lifecycle, store, &k8s.Client{}, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	afterRestart, err := restarted.WorkerStates(ctx)
	if err != nil || afterRestart.Version.Epoch <= released.Version.Epoch ||
		afterRestart.Workers[worker.ID] != released.Workers[worker.ID] {
		t.Fatalf("restart observations = %v, err=%v, before restart=%v", afterRestart, err, released)
	}
}
