package k8s

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

	reader, err := NewRESTLogReader(srv.URL, "test-token", "", "", "", "agents", srv.Client())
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
	reader, err := NewRESTLogReader("http://127.0.0.1:1", "token", "", "", "", "agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	reader.timeout = 20 * time.Millisecond
	if _, err := reader.ReadContainerLogs(context.Background(), "", "codex", LogOptions{TailLines: 1}); err != ErrNoDeployment {
		t.Fatalf("no deployment err=%v", err)
	}
	if _, err := reader.ReadContainerLogs(context.Background(), "deploy", "pi", LogOptions{TailLines: 1}); !strings.Contains(err.Error(), "unsupported framework") {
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
	reader, err := NewRESTLogReader(srv.URL, "token", "", "", "", "agents", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	reader.timeout = 10 * time.Millisecond
	_, err = reader.ReadContainerLogs(context.Background(), "deploy", "codex", LogOptions{TailLines: 1})
	if !strings.Contains(err.Error(), ErrRequestTimeout.Error()) {
		t.Fatalf("timeout err=%v", err)
	}
}

func TestNewRESTLogReaderCredentialForms(t *testing.T) {
	// 无凭据拒绝（fail-closed）
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", "", "", "", "", "agents", nil); err == nil {
		t.Fatal("无凭据应报错")
	}
	// cert/key 不互补拒绝
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", "", "", "c.pem", "", "agents", nil); err == nil {
		t.Fatal("cert 无 key 应报错")
	}
	// X509-only：真实可解析 PEM 写临时文件，构造成功（#92 live 缺口回归）
	dir := t.TempDir()
	cert := filepath.Join(dir, "client.crt")
	key := filepath.Join(dir, "client.key")
	ca := filepath.Join(dir, "ca.crt")
	for f, content := range map[string]string{cert: testCertPEM, key: testKeyPEM, ca: testCAPEM} {
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", "", ca, cert, key, "agents", nil); err != nil {
		t.Fatalf("X509 形态应构造成功: %v", err)
	}
	// 证书文件损坏拒绝
	if err := os.WriteFile(key, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRESTLogReader("https://127.0.0.1:6443", "", ca, cert, key, "agents", nil); err == nil {
		t.Fatal("坏私钥应报错")
	}
}
