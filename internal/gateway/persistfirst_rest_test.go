package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
)

// Use the production K8s REST adapter and real HTTP decoding. The server commits
// a real merge patch, then loses the reply; this is not a constant-success stub.
func TestPersistFirstRESTCommittedButReplyLost(t *testing.T) {
	for _, mode := range []string{"target", "overwritten", "unreachable"} {
		t.Run(mode, func(t *testing.T) {
			api := newFakeAPIServer(t, fieldsToBytes(testFields()))
			var lost atomic.Bool
			var writes atomic.Int32
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("watch") == "true" {
					api.handleCollection(w, r)
					return
				}
				if r.Method == http.MethodPatch {
					writes.Add(1)
					api.handleNamed(httptest.NewRecorder(), r)
					if mode == "overwritten" {
						api.ExternalPatch(map[string][]byte{SecretKeyUpstreamAPIKey: []byte("external-after-commit")})
					}
					lost.Store(true)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("{")) // response truncated after commitment
					return
				}
				if lost.Load() && mode == "unreachable" {
					w.WriteHeader(503)
					return
				}
				api.handleNamed(w, r)
			}))
			defer front.Close()
			source, err := NewK8sRESTStore(front.URL, "agents", "llm-gateway-secrets", writeToken(t, "test-service-account-token"), "")
			if err != nil {
				t.Fatal(err)
			}
			store := startConfirmationStore(t, source)
			result, err := store.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("persisted-target"))
			if mode == "target" {
				if err != nil || result.Snapshot.ResourceVersion != "2" || result.Snapshot.Responses.APIKey != "persisted-target" {
					t.Fatalf("lost response target verification: %v", err)
				}
			} else if !errors.Is(err, ErrConfigWriteUnknown) {
				t.Fatalf("expected unknown, got %v", err)
			}
			if mode == "overwritten" {
				eventually(t, "subsequent writer survives stream restart", func() bool { return store.Load().Responses.APIKey == "external-after-commit" })
			}
			time.Sleep(20 * time.Millisecond)
			if writes.Load() != 1 {
				t.Fatal("uncertain write was retried")
			}
			api.mu.Lock()
			committed := len(api.patches)
			api.mu.Unlock()
			if committed != 1 {
				t.Fatal("test did not commit exactly one merge patch")
			}
			store.Close() // before closing the HTTP server's long-running watch
		})
	}
}

func TestPersistFirstRESTRejectedWriteKeepsOldSnapshot(t *testing.T) {
	api := newFakeAPIServer(t, fieldsToBytes(testFields()))
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("watch") == "true" {
			api.handleCollection(w, r)
			return
		}
		api.handleNamed(w, r)
	}))
	defer front.Close()
	src, err := NewK8sRESTStore(front.URL, "agents", "llm-gateway-secrets", writeToken(t, "test-token"), "")
	if err != nil {
		t.Fatal(err)
	}
	s := startConfirmationStore(t, src)
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("not-persisted")); !errors.Is(err, ErrConfigWriteRejected) {
		t.Fatalf("expected rejection: %v", err)
	}
	if s.Load().Generation != 1 {
		t.Fatal("rejected HTTP write published")
	}
	s.Close()
}

func TestPersistFirstRealAdminClientConfirmationAndUnknown(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)
	client, err := gatewayclient.NewHTTPClient(srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.UpdateProtocolConfig(context.Background(), "responses", gatewayclient.ConfigUpdate{APIKey: ptr("confirmed-cross-boundary-key")})
	if err != nil || view.Confirmation == nil || view.Confirmation.ResourceVersion != "2" || view.Generation != 2 {
		t.Fatalf("real admin confirmation: %+v %v", view.Confirmation, err)
	}
	fake.FailNextPatch(errors.New("canary-secret-network-detail"))
	_, err = client.UpdateProtocolConfig(context.Background(), "responses", gatewayclient.ConfigUpdate{APIKey: ptr("unknown-cross-boundary-key")})
	var remote *gatewayclient.Error
	if !errors.As(err, &remote) || remote.Code != "config_write_unknown" || remote.Status != 504 {
		t.Fatalf("real admin unknown not preserved: %v", err)
	}
	if strings.Contains(err.Error(), "canary-secret") {
		t.Fatal("source error leaked across API")
	}
}

func TestPersistFirstRESTDoesNotReplayPatchOnRedirect(t *testing.T) {
	var redirectedWrites atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectedWrites.Add(1)
			w.WriteHeader(200)
			return
		}
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	source, err := NewK8sRESTStore(server.URL, "agents", "llm-gateway-secrets", writeToken(t, "test-token"), "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = source.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("redirect-test-key")}, nil, "")
	if err == nil || redirectedWrites.Load() != 0 {
		t.Fatalf("redirect replayed a write: count=%d err=%v", redirectedWrites.Load(), err)
	}
}
