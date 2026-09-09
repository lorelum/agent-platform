package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPIServer —— 最小 Kubernetes API 模拟（单 Secret + watch 流 + patch 记录）。
// 覆盖：GET 解析、watch 五类帧、410、merge patch 语义、token 重读、echo。
type fakeAPIServer struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	rv       int
	data     map[string][]byte
	watchers []http.ResponseWriter
	tokens   []string            // 每次请求的 Bearer（token 重读断言）
	patches  []map[string][]byte // 每次 PATCH 的 data 字段（merge-patch 语义断言）
	patchCT  string              // 最近一次 PATCH 的 Content-Type
	failWith int                 // watch 请求返回该状态码（410 测试）

	watchCalls int
}

func newFakeAPIServer(t *testing.T, initial map[string][]byte) *fakeAPIServer {
	f := &fakeAPIServer{t: t, data: initial, rv: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agents/secrets/llm-gateway-secrets", f.handle)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPIServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("watch") == "true":
		f.mu.Lock()
		f.watchCalls++
		if f.failWith != 0 {
			code := f.failWith
			f.mu.Unlock()
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		f.watchers = append(f.watchers, w)
		f.mu.Unlock()
		<-r.Context().Done() // 持有连接直到客户端断开
		f.mu.Lock()
		f.removeWatcherLocked(w)
		f.mu.Unlock()

	case r.Method == http.MethodGet:
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(f.secretLocked())

	case r.Method == http.MethodPatch:
		var body struct {
			Data map[string][]byte `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.patches = append(f.patches, body.Data)
		f.patchCT = r.Header.Get("Content-Type")
		for k, v := range body.Data { // merge-patch 语义：只改给出的键
			f.data[k] = append([]byte(nil), v...)
		}
		f.rv++
		secret := f.secretLocked()
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(secret)
		f.broadcastFrame("MODIFIED", secret) // apiserver echo

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeAPIServer) secretLocked() secretObject {
	var obj secretObject
	obj.Metadata.ResourceVersion = strconv.Itoa(f.rv)
	obj.Data = make(map[string][]byte, len(f.data))
	for k, v := range f.data {
		obj.Data[k] = append([]byte(nil), v...)
	}
	return obj
}

func (f *fakeAPIServer) removeWatcherLocked(w http.ResponseWriter) {
	for i, cur := range f.watchers {
		if cur == w {
			f.watchers = append(f.watchers[:i], f.watchers[i+1:]...)
			return
		}
	}
}

func (f *fakeAPIServer) broadcastFrame(typ string, obj any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"type": typ, "object": obj})
	b = append(b, '\n')
	for _, w := range f.watchers {
		_, _ = w.Write(b)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}
}

// ExternalPatch 模拟 kubectl patch：改数据、rv 递增并向 watcher 广播。
func (f *fakeAPIServer) ExternalPatch(fields map[string][]byte) {
	f.mu.Lock()
	for k, v := range fields {
		f.data[k] = append([]byte(nil), v...)
	}
	f.rv++
	secret := f.secretLocked()
	f.mu.Unlock()
	f.broadcastFrame("MODIFIED", secret)
}

func (f *fakeAPIServer) tokensSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

func writeToken(t *testing.T, tok string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestK8sRESTGetParsesSecret(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
	})
	tokenFile := writeToken(t, "t0")
	src, err := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	if err != nil {
		t.Fatal(err)
	}
	data, rv, err := src.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rv != "1" || string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-1" {
		t.Fatalf("rv=%s data=%v", rv, data.Fields)
	}
	if toks := api.tokensSeen(); len(toks) != 1 || toks[0] != "Bearer t0" {
		t.Fatalf("token: %v", toks)
	}
}

func TestK8sRESTTokenRereadPerRequest(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	if _, _, err := src.Get(context.Background()); err != nil {
		t.Fatal(err)
	}
	// kubelet 轮换 token：文件内容变化后，下一次请求必须带新 token
	if err := os.WriteFile(tokenFile, []byte("t1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.Get(context.Background()); err != nil {
		t.Fatal(err)
	}
	events := make(chan Event, 4)
	wctx, cancel := context.WithCancel(context.Background())
	go func() { _ = src.Watch(wctx, "1", events) }()
	defer cancel()
	eventually(t, "watch 建立后读 token 记录", func() bool { return len(api.tokensSeen()) >= 3 })
	toks := api.tokensSeen()
	if toks[1] != "Bearer t1" || toks[2] != "Bearer t1" {
		t.Fatalf("token 应每请求重读（轮换后不缓存旧值）: %v", toks)
	}
}

func TestK8sRESTWatchEventKinds(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	events := make(chan Event, 8)
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- src.Watch(wctx, "1", events) }()
	eventually(t, "watch 建立", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 1
	})

	// MODIFIED（外部变更）
	api.ExternalPatch(map[string][]byte{SecretKeyUpstreamAPIKey: []byte("test-upstream-key-2")})
	select {
	case ev := <-events:
		if ev.Type != EventModified || ev.RV != "2" || string(ev.Data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-2" {
			t.Fatalf("MODIFIED: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 MODIFIED")
	}
	// BOOKMARK / DELETED
	api.mu.Lock()
	secret := api.secretLocked()
	api.mu.Unlock()
	api.broadcastFrame("BOOKMARK", secret)
	api.broadcastFrame("DELETED", secret)
	for i := 0; i < 2; i++ {
		select {
		case ev := <-events:
			if ev.Type != EventBookmark && ev.Type != EventDeleted {
				t.Fatalf("期望 BOOKMARK/DELETED: %+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("未收到 BOOKMARK/DELETED")
		}
	}
}

func TestK8sRESTWatchUnknownTypeErrors(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	events := make(chan Event, 4)
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- src.Watch(wctx, "1", events) }()
	eventually(t, "watch 建立", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 1
	})
	api.mu.Lock()
	secret := api.secretLocked()
	api.mu.Unlock()
	api.broadcastFrame("WEIRD", secret)

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "未知事件类型") {
			t.Fatalf("未知类型应报错触发 relist: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Watch 未因未知类型退出")
	}
}

// 回归 PR #67 review S2：apiserver 发送 ERROR 帧后保持连接——Watch 必须主动
// 结束当前流（410 类立即 relist，其他 ERROR 交由上层退避重连），不能继续读。
func TestK8sRESTWatchErrorFrameTerminatesWatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"410 Gone", http.StatusGone},
		{"500 Internal", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t, map[string][]byte{
				SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
				SecretKeyUpstreamAPIKey:  []byte("k"),
				SecretKeyAdminToken:      []byte("a"),
			})
			tokenFile := writeToken(t, "t0")
			src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

			events := make(chan Event, 4)
			wctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- src.Watch(wctx, "1", events) }()
			eventually(t, "watch 建立", func() bool {
				api.mu.Lock()
				defer api.mu.Unlock()
				return api.watchCalls >= 1
			})
			// ERROR 帧后服务端不关连接（watcher handler 仍阻塞在 ctx.Done）
			api.broadcastFrame("ERROR", map[string]any{"kind": "Status", "code": tc.code, "reason": "TestReason"})

			select {
			case err := <-errCh:
				if tc.code == http.StatusGone {
					if !errors.Is(err, ErrWatchGone) {
						t.Fatalf("410 ERROR 应返回 ErrWatchGone: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "ERROR") {
					t.Fatalf("非 410 ERROR 应返回错误: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Watch 未因 ERROR 帧退出（继续读了终止后的流）")
			}
			cancel()
		})
	}
}

// ERROR 帧 → Watch 终止 → Store 立即/退避 relist 并重建 watch（端到端）。
func TestK8sRESTStoreRecoversAfterErrorFrame(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	s, err := StartStore(context.Background(), src, StoreOptions{
		BackoffBase: time.Millisecond, BackoffMax: 3 * time.Millisecond, PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	eventually(t, "首次 watch 建立", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 1
	})

	api.broadcastFrame("ERROR", map[string]any{"kind": "Status", "code": 410, "reason": "Expired"})
	// 410 → 立即 relist → 重建 watch
	eventually(t, "ERROR 帧后重建 watch", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 2
	})
	// 重建后热载仍工作
	api.ExternalPatch(map[string][]byte{SecretKeyUpstreamAPIKey: []byte("test-upstream-key-2")})
	eventually(t, "恢复后热载", func() bool { return s.Load().UpstreamAPIKey == "test-upstream-key-2" })
}

func TestK8sRESTWatch410Gone(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{SecretKeyAdminToken: []byte("a")})
	api.mu.Lock()
	api.failWith = http.StatusGone
	api.mu.Unlock()
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	if err := src.Watch(context.Background(), "1", make(chan Event)); !errors.Is(err, ErrWatchGone) {
		t.Fatalf("410 应返回 ErrWatchGone: %v", err)
	}
}

func TestK8sRESTPatchMergePatchSemantics(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	rv, err := src.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("test-upstream-key-2")})
	if err != nil || rv != "2" {
		t.Fatalf("patch: rv=%s err=%v", rv, err)
	}
	api.mu.Lock()
	patches, ct := append([]map[string][]byte(nil), api.patches...), api.patchCT
	baseURL := string(api.data[SecretKeyUpstreamBaseURL])
	adminTok := string(api.data[SecretKeyAdminToken])
	api.mu.Unlock()

	if len(patches) != 1 || len(patches[0]) != 1 || string(patches[0][SecretKeyUpstreamAPIKey]) != "test-upstream-key-2" {
		t.Fatalf("merge patch 只应包含自有更新字段: %+v", patches)
	}
	if ct != "application/merge-patch+json" {
		t.Fatalf("Content-Type: %s", ct)
	}
	if baseURL != "http://upstream.example:3000" || adminTok != "a" {
		t.Fatal("patch 不得覆盖未涉及的键")
	}
}

func TestK8sRESTStoreIntegrationWithStore(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
	})
	tokenFile := writeToken(t, "t0")
	src, err := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := StartStore(context.Background(), src, StoreOptions{
		BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond, PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore（经 REST 源）: %v", err)
	}
	defer s.Close()
	eventually(t, "watch 建立", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 1
	})

	// admin PUT → 服务端收到 merge patch；echo 不误增 generation
	if changed, gen, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2")); err != nil || !changed || gen != 2 {
		t.Fatalf("apply: changed=%v gen=%d err=%v", changed, gen, err)
	}
	eventually(t, "写回完成 + echo 去重", func() bool {
		return s.Persist().Status == PersistSynced && s.Persist().ResourceVersion == "2" && s.Load().Generation == 2
	})

	// 外部 patch → 热载（admin token 轮换经 watch 生效）
	api.ExternalPatch(map[string][]byte{SecretKeyAdminToken: []byte("test-admin-token-2")})
	eventually(t, "外部变更热载", func() bool {
		return s.AdminToken() == "test-admin-token-2" && s.Load().Generation == 3
	})
}
