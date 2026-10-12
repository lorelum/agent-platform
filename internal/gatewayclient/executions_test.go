package gatewayclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// 实例 ID 只能来自受管理鉴权保护的 /admin/config 头：不得探测 /admin/health，也不依赖上游可达。
func TestExecutionInstanceReadsHeaderFromAdminConfigOnly(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/admin/config":
			w.Header().Set("X-Gateway-Instance-Id", "gw-7")
			_, _ = w.Write([]byte(`{"upstreamBaseURL":"https://upstream.example","generation":1}`))
		case "/admin/health":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewHTTPClient(server.URL, server.URL, "fixture-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.ExecutionInstance(context.Background())
	if err != nil || id != "gw-7" {
		t.Fatalf("ExecutionInstance = %q, %v; want gw-7", id, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(paths, []string{"/admin/config"}) {
		t.Fatalf("requested paths = %v; want only /admin/config", paths)
	}
}

// 远端状态留在 Error.Remote 供启动分类；缺头是带 Code 的类型化错误。
func TestExecutionInstanceErrorsKeepRemoteStatusOrCode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		withHeader bool
		wantRemote int
		wantCode   string
	}{
		{"unauthorized", http.StatusUnauthorized, false, http.StatusUnauthorized, ""},
		{"forbidden", http.StatusForbidden, false, http.StatusForbidden, ""},
		{"unavailable", http.StatusServiceUnavailable, false, http.StatusServiceUnavailable, ""},
		{"incompatible", http.StatusNotFound, false, http.StatusNotFound, ""},
		{"missing instance header", http.StatusOK, false, 0, "instance_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/config" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tc.withHeader {
					w.Header().Set("X-Gateway-Instance-Id", "gw-7")
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)
			client, err := NewHTTPClient(server.URL, server.URL, "fixture-token", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ExecutionInstance(context.Background())
			var gwErr *Error
			if !errors.As(err, &gwErr) {
				t.Fatalf("err = %v (%T); want *Error", err, err)
			}
			if gwErr.Remote != tc.wantRemote || gwErr.Code != tc.wantCode {
				t.Fatalf("Remote=%d Code=%q; want Remote=%d Code=%q", gwErr.Remote, gwErr.Code, tc.wantRemote, tc.wantCode)
			}
		})
	}
}
