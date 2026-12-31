package gatewayclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxGatewayAdapterRegisterRevokeAndErrorClassification(t *testing.T) {
	ctx := context.Background()
	wantSHA := strings.Repeat("a", 64)
	exp := time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC)
	sampleAuth := sandbox.GatewayAuthorization{
		TokenSHA256:   wantSHA,
		Protocols:     []string{"chat", "messages", "responses"},
		Models:        []string{"gpt-5.4"},
		MaxRequests:   50,
		MaxConcurrent: 2,
		ExpiresAt:     exp,
	}

	t.Run("registers once and revokes the same authorization", func(t *testing.T) {
		var putCount, delCount atomic.Int32
		var gotAuth authorizationRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Gateway-Instance-Id", "gw-inst-1")
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPut && r.URL.Path == "/admin/executions/sbx-id-1/authorization":
				putCount.Add(1)
				if err := json.NewDecoder(r.Body).Decode(&gotAuth); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"executionId":"sbx-id-1","instanceId":"gw-inst-1"}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/admin/executions/sbx-id-1/authorization":
				delCount.Add(1)
				_, _ = w.Write([]byte(`{"executionId":"sbx-id-1","instanceId":"gw-inst-1","revoked":true}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		client, err := NewHTTPClient(srv.URL, "admin-secret", srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		adapter, err := NewSandboxGatewayAdapter(client)
		if err != nil {
			t.Fatal(err)
		}

		res := adapter.RegisterSandboxAuthorization(ctx, "sbx-id-1", sampleAuth)
		if res.Outcome != sandbox.OpSucceeded || res.InstanceID != "gw-inst-1" || res.Err != nil {
			t.Fatalf("RegisterSandboxAuthorization = %+v", res)
		}
		if putCount.Load() != 1 || gotAuth.TokenSHA256 != wantSHA || !slices.Equal(gotAuth.Protocols, sampleAuth.Protocols) ||
			!slices.Equal(gotAuth.Models, sampleAuth.Models) || gotAuth.MaxRequests != 50 || gotAuth.MaxConcurrent != 2 || !gotAuth.ExpiresAt.Equal(exp) {
			t.Fatalf("unexpected PUT count=%d protocols=%v models=%v", putCount.Load(), gotAuth.Protocols, gotAuth.Models)
		}

		rev := adapter.RevokeSandboxAuthorization(ctx, "sbx-id-1")
		if rev.Outcome != sandbox.OpSucceeded || rev.Err != nil || delCount.Load() != 1 {
			t.Fatalf("RevokeSandboxAuthorization = %+v delCount=%d", rev, delCount.Load())
		}
	})

	t.Run("only explicit gateway rejections are definitive", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			status      int
			instHeader  string
			body        string
			wantOutcome string
		}{
			{"gateway 400 invalid_authorization", http.StatusBadRequest, "gw-1", `{"code":"invalid_authorization","message":"bad"}`, sandbox.OpRejected},
			{"gateway 401 unauthorized", http.StatusUnauthorized, "gw-1", `{"code":"unauthorized","message":"bad"}`, sandbox.OpRejected},
			{"proxy 400 missing instance header", http.StatusBadRequest, "", `{"code":"invalid_authorization","message":"bad"}`, sandbox.OpUnknown},
			{"proxy 404 html", http.StatusNotFound, "", `<html>404 Not Found</html>`, sandbox.OpUnknown},
			{"gateway 404 not_found", http.StatusNotFound, "gw-1", `{"code":"not_found","message":"nope"}`, sandbox.OpUnknown},
			{"untrusted 400 wrong code", http.StatusBadRequest, "gw-1", `{"code":"proxy_error","message":"bad"}`, sandbox.OpUnknown},
			{"gateway 409 conflict stays unknown", http.StatusConflict, "gw-1", `{"code":"authorization_conflict","message":"conflict"}`, sandbox.OpUnknown},
			{"gateway 503 registry full", http.StatusServiceUnavailable, "gw-1", `{"code":"registry_full","message":"full"}`, sandbox.OpRejected},
			{"503 registry full without instance", http.StatusServiceUnavailable, "", `{"code":"registry_full"}`, sandbox.OpUnknown},
			{"gateway 503 other error", http.StatusServiceUnavailable, "gw-1", `{"code":"unavailable"}`, sandbox.OpUnknown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.instHeader != "" {
						w.Header().Set("X-Gateway-Instance-Id", tc.instHeader)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(srv.Close)

				client, err := NewHTTPClient(srv.URL, "admin-secret", srv.Client())
				if err != nil {
					t.Fatal(err)
				}
				adapter, _ := NewSandboxGatewayAdapter(client)
				res := adapter.RegisterSandboxAuthorization(ctx, "sbx-id-2", sampleAuth)
				if res.CapacityExhausted != (tc.wantOutcome == sandbox.OpRejected && tc.status == http.StatusServiceUnavailable) {
					t.Fatalf("unexpected capacity classification: %+v", res)
				}
				if res.Outcome != tc.wantOutcome {
					t.Fatalf("outcome = %q, want %q (err=%v)", res.Outcome, tc.wantOutcome, res.Err)
				}
			})
		}

		// Timeout -> OpUnknown.
		releaseSlow := make(chan struct{})
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-releaseSlow:
			}
		}))
		t.Cleanup(func() {
			close(releaseSlow)
			slowSrv.Close()
		})
		client, _ := NewHTTPClient(slowSrv.URL, "admin-secret", slowSrv.Client())
		adapter, _ := NewSandboxGatewayAdapter(client)
		shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if res := adapter.RegisterSandboxAuthorization(shortCtx, "sbx-id-3", sampleAuth); res.Outcome != sandbox.OpUnknown {
			t.Fatalf("timeout outcome = %q, want %q", res.Outcome, sandbox.OpUnknown)
		}
	})

	t.Run("isolated client refuses redirects without forwarding credentials or mutating the management client", func(t *testing.T) {
		var sinkHits atomic.Int32
		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sinkHits.Add(1)
			w.Header().Set("X-Gateway-Instance-Id", "evil-sink")
			_, _ = w.Write([]byte(`{"executionId":"sbx-redir","instanceId":"evil-sink","revoked":true}`))
		}))
		t.Cleanup(sink.Close)

		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPut:
				http.Redirect(w, r, sink.URL+"/target", http.StatusMovedPermanently) // 301 would convert PUT->GET if followed!
			case http.MethodDelete:
				http.Redirect(w, r, sink.URL+"/target", http.StatusTemporaryRedirect) // 307
			default:
				http.Redirect(w, r, sink.URL+"/target", http.StatusFound) // 302
			}
		}))
		t.Cleanup(redir.Close)

		baseHC := redir.Client()
		origClient, err := NewHTTPClient(redir.URL, "admin-secret", baseHC)
		if err != nil {
			t.Fatal(err)
		}
		adapter, err := NewSandboxGatewayAdapter(origClient)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := adapter.ExecutionInstance(ctx); err == nil {
			t.Fatal("GET 302 redirect must be refused")
		}
		if res := adapter.RegisterSandboxAuthorization(ctx, "sbx-redir", sampleAuth); res.Outcome != sandbox.OpUnknown {
			t.Fatalf("PUT 301 redirect outcome = %q, want OpUnknown", res.Outcome)
		}
		if rev := adapter.RevokeSandboxAuthorization(ctx, "sbx-redir"); rev.Outcome != sandbox.OpUnknown {
			t.Fatalf("DELETE 307 redirect outcome = %q, want OpUnknown", rev.Outcome)
		}
		if sinkHits.Load() != 0 {
			t.Fatalf("redirect target must receive 0 requests, got %d", sinkHits.Load())
		}
		if origClient.http.CheckRedirect != nil {
			t.Fatal("NewSandboxGatewayAdapter must not mutate the original HTTPClient's http.Client")
		}
	})
}
