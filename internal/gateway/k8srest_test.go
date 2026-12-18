package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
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
// 路径行为对齐 k8s 1.36 实测：watch 只在集合路径 + fieldSelector 下成立；
// 单对象路径带 ?watch=true 仍按 get 处理、返回明文对象（2026-09-09 live 事故）。
type fakeAPIServer struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	rv       int
	history  []secretObject
	data     map[string][]byte
	watchers []*fakeAPIServerWatcher
	tokens   []string            // 每次请求的 Bearer（token 重读断言）
	patches  []map[string][]byte // 每次 PATCH 的 data 字段（merge-patch 语义断言）
	patchCT  string              // 最近一次 PATCH 的 Content-Type
	failWith int                 // 集合 watch 请求返回该状态码（410 测试）

	compactedBelowRV       int      // >0 时：非空 resourceVersion < 该值返回 410 ERROR 帧（模拟 etcd 压缩窗）
	clusterRV              int      // >0 时：空 resourceVersion watch 建流后发送该 RV 的 BOOKMARK
	namedWatchCalls        int      // 单对象路径上 watch=true 的命中（契约断言：必须为 0）
	watchQueries           []string // 集合 watch 的原始 query（fieldSelector/RV 契约断言）
	plainOnCollectionWatch bool     // 集合 watch 返回明文对象（live 事故回归）
	patchPreconditions     []string // 每次 PATCH 携带的 metadata.resourceVersion（""=未带）
	watchCalls             int
}

type fakeAPIServerWatcher struct {
	w      http.ResponseWriter
	closed chan struct{}
}

func newFakeAPIServer(t *testing.T, initial map[string][]byte) *fakeAPIServer {
	f := &fakeAPIServer{t: t, data: initial, rv: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/agents/secrets/llm-gateway-secrets", f.handleNamed)
	mux.HandleFunc("/api/v1/namespaces/agents/secrets", f.handleCollection)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPIServer) recordToken(r *http.Request) {
	f.mu.Lock()
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	f.mu.Unlock()
}

// handleNamed 对齐 1.36 实测语义：GET（含 watch=true——被无视）返回明文对象；PATCH 走 merge-patch。
func (f *fakeAPIServer) handleNamed(w http.ResponseWriter, r *http.Request) {
	f.recordToken(r)
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("watch") == "true" {
			f.mu.Lock()
			f.namedWatchCalls++
			f.mu.Unlock()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(f.secretLocked())
	case http.MethodPatch:
		var body struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Data map[string][]byte `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		// merge-patch 携带 resourceVersion = 乐观并发前置条件（对齐真实
		// apiserver 语义，#186）：与当前 rv 不一致 → 409，写入不落盘。
		// 被拒绝的写入不推进 rv（真实 apiserver 只有成功写入才产生新版本）。
		if body.Metadata.ResourceVersion != "" && body.Metadata.ResourceVersion != strconv.Itoa(f.rv) {
			f.patchPreconditions = append(f.patchPreconditions, body.Metadata.ResourceVersion)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":   "Status",
				"code":   http.StatusConflict,
				"reason": "Conflict",
			})
			return
		}
		f.patchPreconditions = append(f.patchPreconditions, body.Metadata.ResourceVersion)
		f.patches = append(f.patches, body.Data)
		f.patchCT = r.Header.Get("Content-Type")
		for k, v := range body.Data { // merge-patch 语义：只改给出的键
			f.data[k] = append([]byte(nil), v...)
		}
		f.rv++
		secret := f.secretLocked()
		f.history = append(f.history, secret)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(secret)
		f.broadcastFrame("MODIFIED", secret) // apiserver echo
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// handleCollection 伺服 watch 流：要求 watch=true 且 fieldSelector 指向目标对象
// （缺失即 400，对齐真服务端校验口径）。
func (f *fakeAPIServer) handleCollection(w http.ResponseWriter, r *http.Request) {
	f.recordToken(r)
	if r.Method != http.MethodGet || r.URL.Query().Get("watch") != "true" {
		http.Error(w, "collection 端点仅接受 watch", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.watchCalls++
	f.watchQueries = append(f.watchQueries, r.URL.RawQuery)
	if r.URL.Query().Get("fieldSelector") != "metadata.name=llm-gateway-secrets" {
		f.mu.Unlock()
		http.Error(w, "watch 必须带 metadata.name fieldSelector", http.StatusBadRequest)
		return
	}
	if f.failWith != 0 {
		code := f.failWith
		f.mu.Unlock()
		w.WriteHeader(code)
		return
	}
	if f.plainOnCollectionWatch { // live 事故形态：200 + 明文对象（非 watch 流）
		secret := f.secretLocked()
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(secret)
		return
	}
	rvParam := r.URL.Query().Get("resourceVersion")
	if f.compactedBelowRV > 0 && rvParam != "" {
		since, err := strconv.Atoi(rvParam)
		if err == nil && since < f.compactedBelowRV {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":   "ERROR",
				"object": map[string]any{"kind": "Status", "code": http.StatusGone, "reason": "Expired"},
			})
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if rvParam == "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "ADDED", "object": f.secretLocked()})
		if f.clusterRV > 0 {
			var bm secretObject
			bm.Metadata.ResourceVersion = strconv.Itoa(f.clusterRV)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "BOOKMARK", "object": bm})
		}
	} else {
		since, _ := strconv.Atoi(rvParam)
		for _, obj := range f.history {
			version, _ := strconv.Atoi(obj.Metadata.ResourceVersion)
			if version > since {
				_ = json.NewEncoder(w).Encode(map[string]any{"type": "MODIFIED", "object": obj})
			}
		}
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	watcher := &fakeAPIServerWatcher{w: w, closed: make(chan struct{})}
	f.watchers = append(f.watchers, watcher)
	f.mu.Unlock()
	select {
	case <-r.Context().Done():
	case <-watcher.closed:
	}
	f.mu.Lock()
	f.removeWatcherLocked(watcher)
	f.mu.Unlock()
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

func (f *fakeAPIServer) removeWatcherLocked(w *fakeAPIServerWatcher) {
	for i, cur := range f.watchers {
		if cur == w {
			f.watchers = append(f.watchers[:i], f.watchers[i+1:]...)
			return
		}
	}
}

func (f *fakeAPIServer) closeWatchers() {
	f.mu.Lock()
	ws := append([]*fakeAPIServerWatcher(nil), f.watchers...)
	f.watchers = nil
	f.mu.Unlock()
	for _, watcher := range ws {
		close(watcher.closed)
	}
}

func (f *fakeAPIServer) broadcastFrame(typ string, obj any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"type": typ, "object": obj})
	b = append(b, '\n')
	for _, watcher := range f.watchers {
		_, _ = watcher.w.Write(b)
		if fl, ok := watcher.w.(http.Flusher); ok {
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
	f.history = append(f.history, secret)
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
				SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
	eventually(t, "恢复后热载", func() bool { return s.Load().Responses.APIKey == "test-upstream-key-2" })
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

// 契约锁定（2026-09-09 live 事故根因）：watch 必须打集合路径并带
// fieldSelector——单对象路径 ?watch=true 在 k8s 1.36 被归类为 get 动词，
// 返回明文 Secret 对象，导致 "unexpected end of JSON input" 重连循环。
func TestK8sRESTWatchUsesCollectionWithFieldSelector(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	events := make(chan Event, 4)
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = src.Watch(wctx, "1", events) }()
	eventually(t, "watch 建立（集合路径）", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 1
	})

	api.mu.Lock()
	queries := append([]string(nil), api.watchQueries...)
	named := api.namedWatchCalls
	api.mu.Unlock()
	if named != 0 {
		t.Fatalf("watch=true 不得打单对象路径（1.36 会当作 get 返回明文对象）: 命中 %d 次", named)
	}
	if len(queries) == 0 {
		t.Fatal("集合 watch 未记录查询")
	}
	q, err := url.ParseQuery(queries[0])
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("watch") != "true" ||
		q.Get("fieldSelector") != "metadata.name=llm-gateway-secrets" ||
		q.Get("resourceVersion") != "1" ||
		q.Get("allowWatchBookmarks") != "true" {
		t.Fatalf("watch 查询参数契约不匹配: %s", queries[0])
	}
}

// 回归（live 事故第二层教训）：watch 响应 200 但内容是明文对象（无
// type/object 包装）时，必须报出可定位的错误，而不是无信息的
// "unexpected end of JSON input"。
// （#183 P0 追加）错误串必须零携带 Secret 内容——明文与 base64 形态都算泄露
// （base64 不是脱敏）。
func TestK8sRESTWatchPlainObjectResponseFailsLoudly(t *testing.T) {
	marker := "marker-upstream-key-do-not-leak"
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte(marker),
		SecretKeyAdminToken:      []byte("a"),
	})
	api.mu.Lock()
	api.plainOnCollectionWatch = true
	api.mu.Unlock()
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	err := src.Watch(context.Background(), "1", make(chan Event))
	if err == nil || !strings.Contains(err.Error(), "缺 object 字段") {
		t.Fatalf("明文对象响应应报可诊断错误: %v", err)
	}
	if strings.Contains(err.Error(), "unexpected end of JSON input") {
		t.Fatalf("错误不应退化为无信息 EOF 字样: %v", err)
	}
	if !strings.Contains(err.Error(), "帧长") {
		t.Fatalf("错误应保留帧长度等可定位信息: %v", err)
	}
	if leaked := containsSecret(err.Error(), marker); leaked != "" {
		t.Fatalf("错误串携带了 Secret 内容（%s 形态），red-line 违规: %v", leaked, err)
	}
}

// containsSecret 判断 s 是否携带 marker 的明文或 base64 形态——redaction 断言
// 的统一口径（异常响应对端是 JSON 时，正文里出现的是 base64 编码的 data 值）。
func containsSecret(s, marker string) string {
	if strings.Contains(s, marker) {
		return "明文"
	}
	if enc := base64.StdEncoding.EncodeToString([]byte(marker)); strings.Contains(s, enc) {
		return "base64"
	}
	return ""
}

// TestK8sRESTPlainObjectWatchRedactedThroughStore —— P0 全链路泄露回归：
// 明文 Secret 对象的 watch 异常 → k8srest 错误串 → store.go runWatch 断开日志，
// 任何一环都不得携带 Secret 内容（k8srest 错误串的内容无关不变式 + 日志聚合链）。
func TestK8sRESTPlainObjectWatchRedactedThroughStore(t *testing.T) {
	marker := "marker-upstream-key-do-not-leak"
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte(marker),
		SecretKeyAdminToken:      []byte("a"),
	})
	api.mu.Lock()
	api.plainOnCollectionWatch = true
	api.mu.Unlock()
	tokenFile := writeToken(t, "t0")
	src, err := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s, err := StartStore(context.Background(), src, StoreOptions{
		Log:         log.New(&buf, "", 0),
		BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond,
		PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	eventually(t, "watch 持续失败重连", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return len(api.watchQueries) >= 3
	})
	s.Close()
	out := buf.String()
	if !strings.Contains(out, "secret watch 断开") {
		t.Fatalf("断开日志未出现，无法验证 redaction:\n%s", out)
	}
	if leaked := containsSecret(out, marker); leaked != "" {
		t.Fatalf("watch 断开日志携带了 Secret 内容（%s 形态），red-line 违规:\n%s", leaked, out)
	}
}

func TestK8sRESTPatchMergePatchSemantics(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	_, rv, err := src.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("test-upstream-key-2")}, nil, "")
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
	if baseURL != "http://upstream.example.svc:3000" || adminTok != "a" {
		t.Fatal("patch 不得覆盖未涉及的键")
	}
}

// TestK8sRESTPatchPreconditionConflict（#186）：merge-patch 携带
// metadata.resourceVersion 作为前置条件——与当前 rv 不一致 → 409 →
// ErrSecretConflict，写入不落盘；不带前置条件（空串）不受影响。
func TestK8sRESTPatchPreconditionConflict(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("k"),
		SecretKeyAdminToken:      []byte("a"),
	})
	tokenFile := writeToken(t, "t0")
	src, _ := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")

	// 初始 rv=1：不带前置条件的写入成功（rv→2），body 不含 metadata
	if _, rv, err := src.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("k2")}, nil, ""); err != nil || rv != "2" {
		t.Fatalf("无前置条件 patch: rv=%s err=%v", rv, err)
	}
	// 携带过期 rv=1（当前 2）→ 409 → ErrSecretConflict，写入不落盘
	if _, _, err := src.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("k3")}, nil, "1"); !errors.Is(err, ErrSecretConflict) {
		t.Fatalf("过期前置条件应报 ErrSecretConflict: %v", err)
	}
	// 携带当前 rv=2 → 成功
	if _, _, err := src.Patch(context.Background(), map[string][]byte{SecretKeyUpstreamAPIKey: []byte("k4")}, nil, "2"); err != nil {
		t.Fatalf("最新前置条件应成功: %v", err)
	}
	api.mu.Lock()
	key := string(api.data[SecretKeyUpstreamAPIKey])
	preconds := append([]string(nil), api.patchPreconditions...)
	api.mu.Unlock()
	if key != "k4" {
		t.Fatalf("冲突写入不得落盘（期望最终 k4）: %s", key)
	}
	if len(preconds) != 3 || preconds[0] != "" || preconds[1] != "1" || preconds[2] != "2" {
		t.Fatalf("前置条件携带序列应为 [空,1,2]: %v", preconds)
	}
}

func TestK8sRESTStoreIntegrationWithStore(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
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
	if result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("test-upstream-key-2")); err != nil || !result.Changed || result.Snapshot.Generation != 2 {
		t.Fatalf("apply: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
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

// 回归（live 410 空转事故）：Secret 长期未修改时，单对象 GET 返回的
// metadata.resourceVersion 早已落出 etcd 压缩窗。旧实现收到 410 后无日志无退避
// relist，再把 GET 返回的同一过期 RV 传回 Watch，陷入 CPU 满载死循环且热载失效。
// 修复后：410 清空游标，以省略 resourceVersion 的集合 watch 从最新修订建流
// （下发初始 ADDED + 最新 BOOKMARK），且后续常规 EOF 轮换不再回填过期单对象 RV。
func TestK8sRESTStoreRecoversFromCompactedObjectRV410(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.infra-prod.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
	})
	api.mu.Lock()
	api.compactedBelowRV = 100
	api.clusterRV = 200
	api.mu.Unlock()

	tokenFile := writeToken(t, "t0")
	src, err := NewK8sRESTStore(api.srv.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	if err != nil {
		t.Fatal(err)
	}
	lb := &lockedBuffer{}
	s, err := StartStore(context.Background(), src, StoreOptions{
		Log:          log.New(lb, "", 0),
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	defer s.Close()

	// 首次 watch(rv=1) 收到 410 后，第二次 watch 省略 resourceVersion 并收到 BOOKMARK(200)
	eventually(t, "410 后以空游标重建 watch 并推进 bookmark", func() bool {
		return s.Persist().Status == PersistSynced && s.Persist().ResourceVersion == "200"
	})
	// 停留片刻确认 watch 稳定持有、不再陷入 410 死循环
	time.Sleep(40 * time.Millisecond)

	api.mu.Lock()
	queries := append([]string(nil), api.watchQueries...)
	calls := api.watchCalls
	api.mu.Unlock()
	if calls != 2 {
		t.Fatalf("期望 2 次 watch（1 次过期 410 + 1 次空游标建流），实际 %d 次: %v", calls, queries)
	}
	q2, err := url.ParseQuery(queries[1])
	if err != nil {
		t.Fatal(err)
	}
	if q2.Has("resourceVersion") {
		t.Fatalf("410 重建 watch 必须省略过期 resourceVersion，实际 query=%q", queries[1])
	}
	if s.Load().Generation != 1 {
		t.Fatalf("初始 ADDED 内容一致不得推进 generation: %d", s.Load().Generation)
	}
	if !strings.Contains(lb.String(), "410") {
		t.Fatalf("410 游标重置应记录可观测日志:\n%s", lb.String())
	}

	// 模拟常规 apiserver 40-60min watch EOF 断开：重连 relist 不得回填过期对象 RV=1
	api.closeWatchers()
	eventually(t, "EOF 后重建 watch", func() bool {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.watchCalls >= 3 && len(api.watchers) == 1
	})
	time.Sleep(30 * time.Millisecond)
	api.mu.Lock()
	callsAfterEOF := api.watchCalls
	q3Raw := api.watchQueries[2]
	api.mu.Unlock()
	if callsAfterEOF != 3 {
		t.Fatalf("常规 EOF 重连后不应再触发 410 循环，期望 3 次 watch，实际 %d", callsAfterEOF)
	}
	q3, err := url.ParseQuery(q3Raw)
	if err != nil {
		t.Fatal(err)
	}
	if q3.Has("resourceVersion") {
		t.Fatalf("常规 relist 后 watch 不应回填过期单对象 RV，实际 query=%q", q3Raw)
	}

	// 恢复后的 watch 正常热载外部变更
	api.ExternalPatch(map[string][]byte{SecretKeyUpstreamAPIKey: []byte("test-upstream-key-2")})
	eventually(t, "恢复后热载外部变更", func() bool {
		return s.Load().Responses.APIKey == "test-upstream-key-2" && s.Load().Generation == 2
	})
}

// TestK8sRESTActivateUpstreamAlias 预置组激活走**生产 SecretStore 路径**
// （k8srest：GET 单对象读预置键 → merge patch 生效槽），验证 #146 的
// 「凭据在 Secret 内拷贝」而非控制面传值。
func TestK8sRESTActivateUpstreamAlias(t *testing.T) {
	api := newFakeAPIServer(t, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
		PresetBaseURLKey("corp"): []byte("http://preset.example.svc:3000"),
		PresetAPIKeyKey("corp"):  []byte("test-preset-key-corp"),
		PresetBaseURLKey("half"): []byte("http://half.example:3000"), // 半配置（缺 key）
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

	result, err := s.ActivateUpstreamAliasConfirmed(context.Background(), ProtocolResponses, "corp")
	if err != nil || !result.Changed || result.Snapshot.Generation != 2 {
		t.Fatalf("激活预置组: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
	}
	if result.Snapshot.ResourceVersion != "2" || result.Persistence.ResourceVersion != "2" {
		t.Fatalf("activation must return its confirmed source version: %+v", result.Persistence)
	}
	if got := s.Load().Responses.Origin.String(); got != "http://preset.example.svc:3000" {
		t.Fatalf("快照未切到预置组: %s", got)
	}
	eventually(t, "写回同步", func() bool { return s.Persist().Status == PersistSynced })
	// 生效槽（服务端 Secret）= 预置组取值；预置组键本身未被改写
	api.mu.Lock()
	activeBase := string(api.data[SecretKeyUpstreamBaseURL])
	activeKey := string(api.data[SecretKeyUpstreamAPIKey])
	presetBase := string(api.data[PresetBaseURLKey("corp")])
	presetKey := string(api.data[PresetAPIKeyKey("corp")])
	api.mu.Unlock()
	if activeBase != "http://preset.example.svc:3000" || activeKey != "test-preset-key-corp" {
		t.Fatalf("生效槽 = (%q, %q)", activeBase, activeKey)
	}
	if presetBase != "http://preset.example.svc:3000" || presetKey != "test-preset-key-corp" {
		t.Fatalf("预置组键被意外改写: (%q, %q)", presetBase, presetKey)
	}
}
