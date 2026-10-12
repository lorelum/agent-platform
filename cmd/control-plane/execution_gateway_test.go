package main

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
)

// execGatewayStub 是真 HTTP 管理面替身，经真实 gatewayclient 访问；只允许 GET /admin/config。
// reply(n) 决定第 n 次请求的状态码与是否带实例 ID 头。
func execGatewayStub(t *testing.T, reply func(n int32) (status int, withInstanceID bool)) (*gatewayclient.HTTPClient, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/admin/config" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status, withID := reply(n)
		if withID {
			w.Header().Set("X-Gateway-Instance-Id", "gw-1")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	client, err := gatewayclient.NewHTTPClient(server.URL, server.URL, "test-admin-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, &calls
}

// hangingGatewayStub 让前 hangs 次请求挂起到客户端断开，之后返回实例 ID；客户端超时为 timeout。
func hangingGatewayStub(t *testing.T, hangs int32, timeout time.Duration) (*gatewayclient.HTTPClient, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= hangs {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("X-Gateway-Instance-Id", "gw-1")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	client, err := gatewayclient.NewHTTPClient(server.URL, server.URL, "test-admin-token", &http.Client{Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return client, &calls
}

func TestWaitExecutionGatewayInstanceRetriesUnavailableUntilReady(t *testing.T) {
	gw, calls := execGatewayStub(t, func(n int32) (int, bool) {
		if n <= 2 {
			return http.StatusServiceUnavailable, false
		}
		return http.StatusOK, true
	})
	id, err := waitExecutionGatewayInstance(context.Background(), gw.ExecutionInstance, 5*time.Second, time.Millisecond)
	if err != nil || id != "gw-1" || calls.Load() != 3 {
		t.Fatalf("id=%q err=%v calls=%d; want gw-1 after 3 calls", id, err, calls.Load())
	}
}

// Flux 同时 rollout 时网关尚未监听：连接失败属于暂时不可用，在预算内重试；
// 预算耗尽返回 context 错误。
func TestWaitExecutionGatewayInstanceRetriesConnectionFailureWithinBudget(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	gw, err := gatewayclient.NewHTTPClient(url, url, "test-admin-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	read := func(ctx context.Context) (string, error) {
		attempts.Add(1)
		return gw.ExecutionInstance(ctx)
	}
	const budget = 200 * time.Millisecond
	start := time.Now()
	_, err = waitExecutionGatewayInstance(context.Background(), read, budget, 5*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || attempts.Load() < 2 {
		t.Fatalf("err=%v attempts=%d; want budget context error after retries", err, attempts.Load())
	}
	if elapsed < budget || elapsed > 5*time.Second {
		t.Fatalf("elapsed=%s; want bounded by budget %s", elapsed, budget)
	}
}

// 单次 HTTP 超时只要总启动 ctx 仍有效，就是暂时传输失败，应在剩余预算内重试。
func TestWaitExecutionGatewayInstanceRetriesRequestTimeoutWithinBudget(t *testing.T) {
	gw, calls := hangingGatewayStub(t, 1, 50*time.Millisecond)
	id, err := waitExecutionGatewayInstance(context.Background(), gw.ExecutionInstance, 5*time.Second, time.Millisecond)
	if err != nil || id != "gw-1" || calls.Load() != 2 {
		t.Fatalf("id=%q err=%v calls=%d; want gw-1 after one timed-out attempt", id, err, calls.Load())
	}
}

// 每次都超时：仍由总预算结束，原因为预算耗尽且最后一次尝试为超时。
func TestWaitExecutionGatewayInstanceBudgetExhaustedByRequestTimeouts(t *testing.T) {
	gw, calls := hangingGatewayStub(t, math.MaxInt32, 50*time.Millisecond)
	const budget = 300 * time.Millisecond
	start := time.Now()
	_, err := waitExecutionGatewayInstance(context.Background(), gw.ExecutionInstance, budget, 5*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() < 2 {
		t.Fatalf("err=%v calls=%d; want budget context error after retries", err, calls.Load())
	}
	if elapsed < budget || elapsed > 5*time.Second {
		t.Fatalf("elapsed=%s; want bounded by budget %s", elapsed, budget)
	}
	if got := executionGatewayReason(err); got != "budget_exhausted/timeout" {
		t.Fatalf("reason=%q; want budget_exhausted/timeout", got)
	}
}

func TestWaitExecutionGatewayInstanceBudgetExhaustedFailsClosed(t *testing.T) {
	gw, calls := execGatewayStub(t, func(int32) (int, bool) { return http.StatusServiceUnavailable, false })
	const budget = 200 * time.Millisecond
	start := time.Now()
	_, err := waitExecutionGatewayInstance(context.Background(), gw.ExecutionInstance, budget, 5*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() < 2 {
		t.Fatalf("err=%v calls=%d; want budget context error after retries", err, calls.Load())
	}
	if elapsed < budget || elapsed > 5*time.Second {
		t.Fatalf("elapsed=%s; want bounded by budget %s", elapsed, budget)
	}
	// 最后一次 503 可能恰被预算截断，归为 timeout；两者都属于预算耗尽。
	if got := executionGatewayReason(err); got != "budget_exhausted/unavailable" && got != "budget_exhausted/timeout" {
		t.Fatalf("reason=%q; want budget_exhausted with last cause", got)
	}
}

// 401/403、缺实例 ID、500/404 等其它远端状态：立即失败，不重试。
func TestWaitExecutionGatewayInstanceFailsFastOnRejectionAndIncompatible(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		withID     bool
		wantReason string
	}{
		{"unauthorized", http.StatusUnauthorized, false, "unauthorized"},
		{"forbidden", http.StatusForbidden, false, "unauthorized"},
		{"missing instance id", http.StatusOK, false, "instance_missing"},
		{"incompatible status", http.StatusNotFound, false, "unexpected_status"},
		{"server error", http.StatusInternalServerError, false, "unexpected_status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw, calls := execGatewayStub(t, func(int32) (int, bool) { return tc.status, tc.withID })
			start := time.Now()
			_, err := waitExecutionGatewayInstance(context.Background(), gw.ExecutionInstance, 10*time.Second, time.Millisecond)
			elapsed := time.Since(start)
			if err == nil || calls.Load() != 1 || elapsed > 5*time.Second {
				t.Fatalf("err=%v calls=%d elapsed=%s; want immediate single-attempt failure", err, calls.Load(), elapsed)
			}
			if got := executionGatewayReason(err); got != tc.wantReason {
				t.Fatalf("reason=%q; want %q", got, tc.wantReason)
			}
		})
	}
}

// 父上下文取消：立即返回 context.Canceled，不重试到预算耗尽。
func TestWaitExecutionGatewayInstanceStopsWhenContextCanceled(t *testing.T) {
	gw, calls := execGatewayStub(t, func(int32) (int, bool) { return http.StatusServiceUnavailable, false })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := waitExecutionGatewayInstance(ctx, gw.ExecutionInstance, 10*time.Second, 5*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) || calls.Load() < 1 || elapsed > 5*time.Second {
		t.Fatalf("err=%v calls=%d elapsed=%s; want prompt context.Canceled", err, calls.Load(), elapsed)
	}
	if got := executionGatewayReason(err); got != "canceled" {
		t.Fatalf("reason=%q; want canceled", got)
	}
}
