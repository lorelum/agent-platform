package k8s

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRESTLogReaderSelectsReadyPodAndStreamsLogs(t *testing.T) {
	var gotLogQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/api/v1/namespaces/agents/pods":
			if got := r.URL.Query().Get("labelSelector"); got != "worker=deploy-1" {
				t.Errorf("selector = %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"items":[
				{"metadata":{"name":"pod-b"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}},
				{"metadata":{"name":"pod-not-ready"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"False"}]}},
				{"metadata":{"name":"pod-a"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}
			]}`)
		case "/api/v1/namespaces/agents/pods/pod-a/log":
			gotLogQuery = r.URL.Query()
			_, _ = io.WriteString(w, "line-1\nline-2\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reader, err := NewRESTLogReader(srv.URL, ClientAuth{BearerToken: "test-token"}, "", "agents", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	stream, err := reader.ReadContainerLogs(context.Background(), "deploy-1", "codex", LogOptions{TailLines: 25, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	body, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "line-1\nline-2\n" {
		t.Fatalf("body=%q", body)
	}
	if gotLogQuery.Get("tailLines") != "25" || gotLogQuery.Get("follow") != "true" || gotLogQuery.Get("container") != "codex" {
		t.Fatalf("log query=%v", gotLogQuery)
	}
}

func TestRESTLogReaderErrors(t *testing.T) {
	reader, err := NewRESTLogReader("http://127.0.0.1:1", ClientAuth{BearerToken: "token"}, "", "agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	reader.timeout = 20 * time.Millisecond
	if _, err := reader.ReadContainerLogs(context.Background(), "", "codex", LogOptions{TailLines: 1}); err != ErrNoDeployment {
		t.Fatalf("no deployment err=%v", err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy", "unsupported", LogOptions{TailLines: 1}); !strings.Contains(err.Error(), "unsupported framework") {
		t.Fatalf("unsupported framework err=%v", err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy", "codex", LogOptions{TailLines: 0}); err == nil {
		t.Fatal("invalid tail should fail")
	}
}

func TestRESTLogReaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()
	reader, err := NewRESTLogReader(srv.URL, ClientAuth{BearerToken: "token"}, "", "agents", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	reader.timeout = 10 * time.Millisecond
	_, err = reader.ReadContainerLogs(context.Background(), "deploy", "codex", LogOptions{TailLines: 1})
	if !strings.Contains(err.Error(), ErrRequestTimeout.Error()) {
		t.Fatalf("timeout err=%v", err)
	}
}

type logRoundTripper func(*http.Request) (*http.Response, error)

func (f logRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type countedLogBody struct {
	io.Reader
	closed chan struct{}
	count  atomic.Int32
}

func (b *countedLogBody) Close() error {
	if b.count.Add(1) == 1 {
		close(b.closed)
	}
	return nil
}

func TestLogHeaderTimeoutClosesLateResponse(t *testing.T) {
	body := &countedLogBody{Reader: strings.NewReader("late"), closed: make(chan struct{})}
	release := make(chan struct{})
	client := &http.Client{Transport: logRoundTripper(func(req *http.Request) (*http.Response, error) {
		<-release
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})}
	req, err := http.NewRequest(http.MethodGet, "http://kubernetes/pods/worker/log", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := doWithHeaderTimeout(client, req, 10*time.Millisecond)
	close(release)
	if !errors.Is(err, ErrRequestTimeout) || resp != nil {
		t.Fatalf("response=%v, error=%v", resp, err)
	}
	select {
	case <-body.closed:
		if got := body.count.Load(); got != 1 {
			t.Fatalf("response body closed %d times", got)
		}
	case <-time.After(time.Second):
		t.Fatal("late response body remained open")
	}
}

func TestLogHeaderTimeoutKeepsFollowBodyOpen(t *testing.T) {
	const timeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		select {
		case <-release:
			_, _ = io.WriteString(w, "line\n")
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/log?follow=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := doWithHeaderTimeout(srv.Client(), req, timeout)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(2 * timeout)
	close(release)
	data := make([]byte, len("line\n"))
	if _, err := io.ReadFull(resp.Body, data); err != nil || string(data) != "line\n" {
		t.Fatalf("follow data=%q, error=%v", data, err)
	}
	cancel()
	if _, err := resp.Body.Read(data); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after caller cancellation: %v", err)
	}
}

func TestNewRESTLogReaderCredentialForms(t *testing.T) {
	// 无凭据拒绝（fail-closed）
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", ClientAuth{}, "", "agents", nil); err == nil {
		t.Fatal("无凭据应报错")
	}
	// 双凭据互斥（实际生效者不可判定）
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", ClientAuth{BearerToken: "t", BearerTokenFile: "/x"}, "", "agents", nil); err == nil {
		t.Fatal("token 与 token 文件同时设置应报错")
	}
	// 仅 token 文件 = 合法（in-cluster 投影形态）
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", ClientAuth{BearerTokenFile: "/nonexistent-but-valid-path"}, "", "agents", nil); err != nil {
		t.Fatalf("token 文件形态应构造成功, err=%v", err)
	}
	// CA 文件损坏拒绝（Bearer + 坏 CA）
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", ClientAuth{BearerToken: "token"}, ca, "agents", nil); err == nil {
		t.Fatal("坏 CA 应报错")
	}
}

// TestRESTLogReaderTokenFileRotation 投影 token 轮换跟随（#132）：token 文件
// 重写后，下一请求携带新值——读侧每请求读取，静态缓存会在 ~1h 轮换后 401/503。
func TestRESTLogReaderTokenFileRotation(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/namespaces/agents/pods":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"pod-a"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`)
		case "/api/v1/namespaces/agents/pods/pod-a/log":
			_, _ = io.WriteString(w, "ok\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reader, err := NewRESTLogReader(srv.URL, ClientAuth{BearerTokenFile: tokenFile}, "", "agents", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy-1", "codex", LogOptions{TailLines: 1}); err != nil {
		t.Fatal(err)
	}
	// 轮换：kubelet 重写投影文件后旧值立即失效
	if err := os.WriteFile(tokenFile, []byte("token-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy-1", "codex", LogOptions{TailLines: 1}); err != nil {
		t.Fatal(err)
	}
	want := []string{"Bearer token-v1", "Bearer token-v1", "Bearer token-v2", "Bearer token-v2"}
	if len(auths) != len(want) {
		t.Fatalf("请求数 %d != %d（每轮 list+log 各一次）", len(auths), len(want))
	}
	for i := range want {
		if auths[i] != want[i] {
			t.Fatalf("第 %d 个请求 Authorization=%q, want %q（token 文件轮换未被跟随）", i, auths[i], want[i])
		}
	}
}

// TestRESTLogReaderEmptyTokenFileRejected 投影文件空白（trim 后为空）fail-closed——
// 拒绝发送畸形 "Authorization: Bearer"（先例：gateway k8srest 空 token 拒绝）。
func TestRESTLogReaderEmptyTokenFileRejected(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := NewRESTLogReader("http://127.0.0.1:1", ClientAuth{BearerTokenFile: tokenFile}, "", "agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy-1", "codex", LogOptions{TailLines: 1}); err == nil || !strings.Contains(err.Error(), "token 文件为空") {
		t.Fatalf("空 token 文件应 fail-closed, got %v", err)
	}
}
