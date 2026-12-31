package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type upstreamHit struct {
	Path, Auth, APIKey string
	Body               string
}

type execEnv struct {
	clock    *fakeClock
	auth     *ExecAuth
	hits     atomic.Int64
	last     atomic.Pointer[upstreamHit]
	handler  atomic.Pointer[http.HandlerFunc] // 覆盖默认上游行为
	upstream *httptest.Server
	exec     *httptest.Server
	admin    *httptest.Server
	plane    *ExecPlane
}

type execEnvOpts struct {
	omitMessages   bool
	maxBufferBytes int64
	maxBodyBytes   int64
	transport      http.RoundTripper
}

func newExecEnv(t *testing.T, o execEnvOpts) *execEnv {
	t.Helper()
	env := &execEnv{clock: &fakeClock{t: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)}}
	env.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		env.last.Store(&upstreamHit{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), APIKey: r.Header.Get("x-api-key"), Body: string(b)})
		if h := env.handler.Load(); h != nil {
			(*h)(w, r)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(env.upstream.Close)

	fields := upstreamFields(env.upstream.URL)
	fields["chat-upstream-base-url"] = env.upstream.URL
	fields["chat-upstream-api-key"] = "chat-slot-key"
	if !o.omitMessages {
		fields["messages-upstream-base-url"] = env.upstream.URL
		fields["messages-upstream-api-key"] = "messages-slot-key"
	}
	store := startTestStoreWithBodyLimit(t, NewFakeSecretStore(fields), o.maxBodyBytes)
	env.auth = NewExecAuth(env.clock.Now)
	env.plane = NewExecPlane(store, env.auth, ExecPlaneOptions{MaxBufferBytes: o.maxBufferBytes, DataPlaneOptions: DataPlaneOptions{Transport: o.transport}})
	env.exec = httptest.NewServer(env.plane)
	t.Cleanup(env.exec.Close)
	env.admin = httptest.NewServer(NewAdminPlane(store, AdminOptions{Exec: env.auth}).Handler())
	t.Cleanup(env.admin.Close)
	return env
}

func tokenDigest(token string) string {
	d := sha256.Sum256([]byte(token))
	return hex.EncodeToString(d[:])
}

type authSpec struct {
	token         string
	protocols     []string
	models        []string
	maxReq, maxCn int
	ttl           time.Duration
}

func (s authSpec) body(env *execEnv) string {
	if s.protocols == nil {
		s.protocols = []string{"responses", "chat", "messages"}
	}
	if s.models == nil {
		s.models = []string{"m1"}
	}
	if s.maxReq == 0 {
		s.maxReq = 100
	}
	if s.maxCn == 0 {
		s.maxCn = 4
	}
	if s.ttl == 0 {
		s.ttl = time.Hour
	}
	b, _ := json.Marshal(ExecAuthorization{
		TokenSHA256: tokenDigest(s.token), Protocols: s.protocols, Models: s.models,
		MaxRequests: s.maxReq, MaxConcurrent: s.maxCn, ExpiresAt: env.clock.Now().Add(s.ttl),
	})
	return string(b)
}

func (env *execEnv) adminReq(t *testing.T, method, id, body string, adminAuth bool) (int, map[string]any, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, env.admin.URL+"/admin/executions/"+id+"/authorization", strings.NewReader(body))
	if adminAuth {
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
	}
	resp, err := env.admin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, resp.Header
}

func (env *execEnv) register(t *testing.T, id string, s authSpec) {
	t.Helper()
	if code, m, _ := env.adminReq(t, "PUT", id, s.body(env), true); code != 200 {
		t.Fatalf("register %s: %d %v", id, code, m)
	}
}

func (env *execEnv) call(t *testing.T, path, token, body string) (int, string, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", env.exec.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := env.exec.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m.Code, string(raw)
}

const reqBody = `{"model":"m1","input":"hi"}`

// ---- 校验顺序、拒绝码、拒绝时上游未被调用 ----

func TestExecRejectionsNeverReachUpstream(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "ok", authSpec{token: "tok-ok"})
	env.register(t, "revoked", authSpec{token: "tok-revoked"})
	env.adminReq(t, "DELETE", "revoked", "", true)
	env.register(t, "short", authSpec{token: "tok-short", ttl: time.Minute})
	env.register(t, "respOnly", authSpec{token: "tok-resp", protocols: []string{"responses"}})
	env.register(t, "zeroLeft", authSpec{token: "tok-limit", maxReq: 1})
	env.clock.Advance(2 * time.Minute) // short 到期（未被清扫前也必须 401）
	// zeroLeft 用掉唯一额度——这一次会触达上游，之后清零计数基线
	if code, _, _ := env.call(t, "/v1/responses", "tok-limit", reqBody); code != 200 {
		t.Fatalf("首次受理应放行: %d", code)
	}
	base := env.hits.Load()

	for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"} {
		for _, tc := range []struct {
			token, body string
			status      int
			code        string
		}{
			{"tok-revoked", reqBody, 401, "authorization_revoked"},
			{"tok-short", reqBody, 401, "authorization_expired"},
			{"tok-ok", `{"model":"other"}`, 403, "model_not_allowed"},
			{"tok-limit", reqBody, 429, "request_limit_exceeded"},
		} {
			if code, ec, _ := env.call(t, path, tc.token, tc.body); code != tc.status || ec != tc.code {
				t.Errorf("%s: got %d %q, want %d %q", path, code, ec, tc.status, tc.code)
			}
		}
	}
	for _, tc := range []struct {
		name, path, token, body string
		status                  int
		code                    string
	}{
		{"无令牌", "/v1/responses", "", reqBody, 401, "invalid_token"},
		{"未知令牌", "/v1/responses", "nope", reqBody, 401, "invalid_token"},
		{"协议不允许", "/v1/chat/completions", "tok-resp", `{"model":"m1"}`, 403, "protocol_not_allowed"},
		{"协议不允许", "/v1/messages", "tok-resp", reqBody, 403, "protocol_not_allowed"},
		{"非 JSON", "/v1/responses", "tok-ok", `not json`, 400, "invalid_request"},
		{"缺 model", "/v1/responses", "tok-ok", `{"input":"x"}`, 400, "invalid_request"},
		{"路径不在白名单", "/v1/models", "tok-ok", reqBody, 404, "not_found"},
	} {
		code, ec, raw := env.call(t, tc.path, tc.token, tc.body)
		if code != tc.status || ec != tc.code {
			t.Errorf("%s: got %d %q (%s), want %d %q", tc.name, code, ec, raw, tc.status, tc.code)
		}
	}
	if got := env.hits.Load(); got != base {
		t.Fatalf("拒绝请求触达了上游: %d 次", got-base)
	}
	// 模型/协议拒绝不消耗额度：tok-ok 仍可成功（maxReq=100 下无从看出，用 limit 令牌另测）
}

func TestExecRejectedRequestsDoNotConsumeQuota(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "e", authSpec{token: "tok", maxReq: 1, models: []string{"m1"}})
	for range 3 {
		if code, _, _ := env.call(t, "/v1/responses", "tok", `{"model":"bad"}`); code != 403 {
			t.Fatalf("model 拒绝: %d", code)
		}
	}
	if code, _, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 200 {
		t.Fatalf("被拒请求不应占额度: %d", code)
	}
}

// ---- 三协议路由与凭据头注入 ----

func TestExecRoutesAndCredentialInjection(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "e", authSpec{token: "exec-token-secret"})
	for _, tc := range []struct {
		path, wantAuth, wantKey string
	}{
		{"/v1/responses", "Bearer test-upstream-key-1", ""},
		{"/v1/chat/completions", "Bearer chat-slot-key", ""},
		{"/v1/messages", "", "messages-slot-key"},
	} {
		for _, via := range []string{"bearer", "x-api-key"} {
			req, _ := http.NewRequest("POST", env.exec.URL+tc.path, strings.NewReader(reqBody))
			if via == "bearer" {
				req.Header.Set("Authorization", "Bearer exec-token-secret")
			} else {
				req.Header.Set("x-api-key", "exec-token-secret")
			}
			req.Header.Set("Proxy-Authorization", "Basic abc")
			resp, err := env.exec.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			h := env.last.Load()
			if resp.StatusCode != 200 || h.Path != tc.path || h.Auth != tc.wantAuth || h.APIKey != tc.wantKey || h.Body != reqBody {
				t.Fatalf("%s via %s: status=%d hit=%+v", tc.path, via, resp.StatusCode, h)
			}
		}
	}
}

func TestExecUnconfiguredProtocolGroupReturns503WithoutUpstream(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{omitMessages: true})
	env.register(t, "e", authSpec{token: "tok", maxReq: 1})
	code, ec, _ := env.call(t, "/v1/messages", "tok", reqBody)
	if code != 503 || ec != "protocol_not_configured" || env.hits.Load() != 0 {
		t.Fatalf("got %d %q hits=%d", code, ec, env.hits.Load())
	}
	if code, _, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 200 {
		t.Fatalf("503 不应消耗额度: %d", code)
	}
}

// ---- 受理即计数 / 并发释放 ----

func TestExecUpstreamFailureStillCountsAgainstQuota(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	env.handler.Store(&h)
	env.register(t, "e", authSpec{token: "tok", maxReq: 2})
	for range 2 {
		if code, _, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 500 {
			t.Fatalf("上游 500 应原样返回: %d", code)
		}
	}
	base := env.hits.Load()
	if code, ec, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 429 || ec != "request_limit_exceeded" || env.hits.Load() != base {
		t.Fatalf("上游失败也应计数: %d %q", code, ec)
	}
}

func TestExecConcurrencyLimitAndRelease(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/responses" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Write([]byte("ok"))
	})
	env.handler.Store(&h)
	env.register(t, "e", authSpec{token: "tok", maxCn: 1})

	done := make(chan int, 1)
	go func() { c, _, _ := env.call(t, "/v1/responses", "tok", reqBody); done <- c }()
	eventually(t, "首请求到达上游", func() bool { return env.hits.Load() == 1 })

	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		if code, ec, _ := env.call(t, path, "tok", reqBody); code != 429 || ec != "concurrency_limit_exceeded" || env.hits.Load() != 1 {
			t.Errorf("%s 并发超限: %d %q hits=%d", path, code, ec, env.hits.Load())
		}
	}
	close(release)
	if c := <-done; c != 200 {
		t.Fatalf("首请求: %d", c)
	}
	if code, _, _ := env.call(t, "/v1/messages", "tok", reqBody); code != 200 {
		t.Fatalf("响应结束后并发槽应释放: %d", code)
	}
}

func TestExecClientDisconnectReleasesConcurrencySlot(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	var first atomic.Bool
	hh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.CompareAndSwap(false, true) {
			<-r.Context().Done() // 阻塞到客户端断开传播
			return
		}
		w.Write([]byte("ok"))
	})
	env.handler.Store(&hh)
	env.register(t, "e", authSpec{token: "tok", maxCn: 1})

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", env.exec.URL+"/v1/responses", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer tok")
	go func() {
		if resp, err := env.exec.Client().Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	eventually(t, "首请求到达上游", func() bool { return env.hits.Load() == 1 })
	cancel()
	eventually(t, "断开后并发槽释放", func() bool {
		code, _, _ := env.call(t, "/v1/responses", "tok", reqBody)
		return code == 200
	})
}

func (env *execEnv) bufInUse() int64 {
	env.plane.bufMu.Lock()
	defer env.plane.bufMu.Unlock()
	return env.plane.bufUse
}

// 读请求体期间授权被撤销/到期：请求不得再转发上游。
func TestExecAuthChangedWhileBufferingBodyIsRejected(t *testing.T) {
	for name, change := range map[string]func(*execEnv){
		"revoked": func(e *execEnv) { e.auth.Revoke("e") },
		"expired": func(e *execEnv) { e.clock.Advance(2 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			env := newExecEnv(t, execEnvOpts{})
			env.register(t, "e", authSpec{token: "tok"})
			pr, pw := io.Pipe()
			req, _ := http.NewRequest("POST", env.exec.URL+"/v1/responses", pr) // 未知长度：chunked
			req.Header.Set("Authorization", "Bearer tok")
			status := make(chan int, 1)
			go func() {
				resp, err := env.exec.Client().Do(req)
				if err != nil {
					status <- -1
					return
				}
				resp.Body.Close()
				status <- resp.StatusCode
			}()
			pw.Write([]byte(`{"model":"m1",`))
			eventually(t, "服务端进入缓冲", func() bool { return env.bufInUse() > 0 })
			change(env)
			pw.Write([]byte(`"input":"hi"}`))
			pw.Close()
			if code := <-status; code != 401 || env.hits.Load() != 0 {
				t.Fatalf("status=%d upstreamHits=%d", code, env.hits.Load())
			}
		})
	}
}

// ---- 缓冲上限 ----

func TestExecGlobalBufferLimitReturns503WithoutUpstream(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{maxBufferBytes: 100})
	env.register(t, "e", authSpec{token: "tok", maxReq: 1})
	big := `{"model":"m1","pad":"` + strings.Repeat("x", 200) + `"}`
	code, ec, _ := env.call(t, "/v1/responses", "tok", big)
	if code != 503 || ec != "buffer_limit_exceeded" || env.hits.Load() != 0 {
		t.Fatalf("got %d %q hits=%d", code, ec, env.hits.Load())
	}
	// 额度未被消耗，额度内的小请求仍可通过，且缓冲额度已归还
	if code, _, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 200 {
		t.Fatalf("小请求: %d", code)
	}
	eventually(t, "缓冲预留归还", func() bool { return env.bufInUse() == 0 })
}

func TestExecStreamReleasesBufferButKeepsConcurrency(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{maxBodyBytes: 64, maxBufferBytes: 64})
	env.register(t, "first", authSpec{token: "first-token", maxCn: 1})
	env.register(t, "second", authSpec{token: "second-token"})
	release := make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if env.hits.Load() != 1 {
			w.Write([]byte("ok"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: opening\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	env.handler.Store(&h)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.exec.URL+"/v1/responses", opaqueReader{strings.NewReader(reqBody)})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer first-token")
	resp, err := env.exec.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	const opening = "data: opening\n\n"
	frame := make([]byte, len(opening))
	if _, err := io.ReadFull(resp.Body, frame); err != nil || string(frame) != opening {
		t.Fatalf("opening frame: %q %v", frame, err)
	}
	if code, ec, _ := env.call(t, "/v1/responses", "first-token", reqBody); code != 429 || ec != "concurrency_limit_exceeded" || env.hits.Load() != 1 {
		t.Fatalf("stream should hold concurrency and release buffer: %d %q hits=%d", code, ec, env.hits.Load())
	}
	if code, _, _ := env.call(t, "/v1/responses", "second-token", reqBody); code != 200 {
		t.Fatalf("independent execution cannot reuse buffer: %d", code)
	}
	if n := env.bufInUse(); n != 0 {
		t.Fatalf("remaining reservation: %d", n)
	}
}

type execTestTransport func(*http.Request) (*http.Response, error)

func (rt execTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestExecReservationSurvivesRoundTripErrorUntilClose(t *testing.T) {
	const limit = int64(len(reqBody))
	var out io.ReadCloser
	var trips int
	env := newExecEnv(t, execEnvOpts{maxBufferBytes: limit, transport: execTestTransport(func(r *http.Request) (*http.Response, error) {
		trips++
		if trips == 1 {
			out = r.Body
			return nil, io.ErrUnexpectedEOF
		}
		if err := r.Body.Close(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})})
	env.register(t, "e", authSpec{token: "tok"})
	call := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		env.plane.ServeHTTP(w, req)
		return w.Code
	}
	if code := call(); code != 502 {
		t.Fatalf("upstream failure: %d", code)
	}
	if code := call(); code != 503 || trips != 1 {
		t.Fatalf("body is still transport-owned: status=%d trips=%d", code, trips)
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(out, first); err != nil || first[0] != reqBody[0] {
		t.Fatalf("delayed upload read: %q %v", first, err)
	}
	for range 2 {
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if code := call(); code != 204 || env.bufInUse() != 0 {
		t.Fatalf("quota was not returned exactly once: status=%d reserved=%d", code, env.bufInUse())
	}
}

func TestExecBodyLargerThanDeclaredIsCut(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "e", authSpec{token: "tok"})
	snap := env.plane.store.Load()
	for _, tc := range []struct {
		length int64
		want   int
	}{
		{snap.MaxBodyBytes + 1, 413}, {int64(len(reqBody)) + 1, 400}, {int64(len(reqBody)) - 1, 413}, {0, 413},
	} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(reqBody))
		req.ContentLength = tc.length
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		env.plane.ServeHTTP(w, req)
		if w.Code != tc.want || env.hits.Load() != 0 || env.bufInUse() != 0 {
			t.Fatalf("declared %d: status=%d hits=%d reserved=%d", tc.length, w.Code, env.hits.Load(), env.bufInUse())
		}
	}
	big := strings.NewReader(strings.Repeat("x", int(snap.MaxBodyBytes)+1))
	req, _ := http.NewRequest("POST", env.exec.URL+"/v1/responses", opaqueReader{big})
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := env.exec.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 413 || env.hits.Load() != 0 || env.bufInUse() != 0 {
		t.Fatalf("超限 chunked: %d hits=%d", resp.StatusCode, env.hits.Load())
	}
}

func TestExecEarlyResponseRetainsUploads(t *testing.T) {
	const size = int64(len(reqBody))
	var pending []io.ReadCloser
	env := newExecEnv(t, execEnvOpts{maxBufferBytes: 2 * size, transport: execTestTransport(func(r *http.Request) (*http.Response, error) {
		pending = append(pending, r.Body)
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})})
	env.register(t, "e", authSpec{token: "tok"})
	for _, want := range []int{204, 204, 503} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		env.plane.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("status %d want %d", w.Code, want)
		}
	}
	if len(pending) != 2 || env.bufInUse() != 2*size {
		t.Fatal("pending uploads not charged")
	}
	for _, body := range pending {
		if err := body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if env.bufInUse() != 0 {
		t.Fatal("upload reservation leaked")
	}
}

// ---- 登记语义 ----

func TestExecRegistrationIdempotencyAndConflicts(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	spec := authSpec{token: "tok-a"}
	env.register(t, "e1", spec)
	env.register(t, "e1", spec) // 同内容幂等

	changed := spec
	changed.maxReq = 7
	if code, m, _ := env.adminReq(t, "PUT", "e1", changed.body(env), true); code != 409 || m["code"] != "authorization_conflict" {
		t.Fatalf("内容不同: %d %v", code, m)
	}
	if code, _, _ := env.adminReq(t, "PUT", "e2", spec.body(env), true); code != 409 {
		t.Fatalf("同令牌换 execution 应 409: %d", code)
	}

	for i := range 2 { // DELETE 幂等
		if code, m, _ := env.adminReq(t, "DELETE", "e1", "", true); code != 200 || m["revoked"] != true {
			t.Fatalf("DELETE #%d: %d %v", i, code, m)
		}
	}
	if code, _, _ := env.adminReq(t, "DELETE", "never-registered", "", true); code != 200 {
		t.Fatalf("未知 id DELETE 应幂等成功: %d", code)
	}
	if code, _, _ := env.adminReq(t, "PUT", "e1", spec.body(env), true); code != 409 {
		t.Fatalf("撤销后同 execution 重登记应 409: %d", code)
	}
	if code, _, _ := env.adminReq(t, "PUT", "e3", spec.body(env), true); code != 409 {
		t.Fatalf("撤销后同令牌换 execution 应 409: %d", code)
	}
	if code, ec, _ := env.call(t, "/v1/responses", "tok-a", reqBody); code != 401 || ec != "authorization_revoked" {
		t.Fatalf("撤销后: %d %q", code, ec)
	}
}

func TestExecRegistrationAdminOnlyAndStrictBody(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	body := authSpec{token: "tok"}.body(env)
	if code, _, _ := env.adminReq(t, "PUT", "e", body, false); code != 401 {
		t.Fatalf("无 admin token: %d", code)
	}
	if code, _, _ := env.adminReq(t, "DELETE", "e", "", false); code != 401 {
		t.Fatalf("无 admin token DELETE: %d", code)
	}
	// 执行令牌不能当 admin token 用
	env.register(t, "e", authSpec{token: "tok"})
	req, _ := http.NewRequest("PUT", env.admin.URL+"/admin/executions/e2/authorization", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	resp, _ := env.admin.Client().Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("执行令牌调登记接口: %d", resp.StatusCode)
	}
	for name, b := range map[string]string{
		"未知字段":     `{"tokenSha256":"` + tokenDigest("x") + `","protocols":["chat"],"models":["m"],"maxRequests":1,"maxConcurrent":1,"expiresAt":"2099-01-01T00:00:00Z","extra":1}`,
		"令牌明文代替摘要": `{"tokenSha256":"plain-token","protocols":["chat"],"models":["m"],"maxRequests":1,"maxConcurrent":1,"expiresAt":"2099-01-01T00:00:00Z"}`,
		"未知协议":     strings.Replace(body, `"responses"`, `"gemini"`, 1),
		"并发超固定上限":  strings.Replace(body, `"maxConcurrent":4`, `"maxConcurrent":9999`, 1),
		"请求数超固定上限": strings.Replace(body, `"maxRequests":100`, `"maxRequests":99999999`, 1),
		"已过期":      strings.Replace(body, `"expiresAt":"2026`, `"expiresAt":"2020`, 1),
	} {
		if code, m, _ := env.adminReq(t, "PUT", "bad", b, true); code != 400 || m["code"] != "invalid_authorization" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
}

func TestExecExpirySweepAndRegistryCapacity(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "short", authSpec{token: "tok-short", ttl: time.Minute})
	if len(env.auth.byID) != 1 {
		t.Fatal("登记数")
	}
	env.clock.Advance(2 * time.Minute)
	if code, _, _ := env.call(t, "/v1/responses", "tok-short", reqBody); code != 401 {
		t.Fatalf("到期后: %d", code)
	}
	if n := env.auth.Sweep(); n != 1 || len(env.auth.byID) != 0 {
		t.Fatalf("清扫: n=%d len=%d", n, len(env.auth.byID))
	}
	if code, ec, _ := env.call(t, "/v1/responses", "tok-short", reqBody); code != 401 || ec != "invalid_token" {
		t.Fatalf("清扫后: %d %q", code, ec)
	}

	// 容量：填满后拒绝；到期腾位后可再登记。直接走 Register 避免 4096 次 HTTP。
	future := env.clock.Now().Add(time.Hour)
	reg := func(i int, exp time.Time) error {
		return env.auth.Register("id-"+strconv.Itoa(i), ExecAuthorization{
			TokenSHA256: tokenDigest("t" + strconv.Itoa(i)), Protocols: []string{"chat"}, Models: []string{"m"},
			MaxRequests: 1, MaxConcurrent: 1, ExpiresAt: exp,
		})
	}
	for i := range MaxExecRegistrations {
		exp := future
		if i == 0 {
			exp = env.clock.Now().Add(time.Minute)
		}
		if err := reg(i, exp); err != nil {
			t.Fatalf("登记 #%d: %v", i, err)
		}
	}
	if code, m, _ := env.adminReq(t, "PUT", "overflow", authSpec{token: "tok-overflow"}.body(env), true); code != 503 || m["code"] != "registry_full" {
		t.Fatalf("超上限: %d %v", code, m)
	}
	if len(env.auth.byID) != MaxExecRegistrations {
		t.Fatalf("内存无界增长: %d", len(env.auth.byID))
	}
	env.clock.Advance(2 * time.Minute) // #0 到期
	if code, _, _ := env.adminReq(t, "PUT", "overflow", authSpec{token: "tok-overflow"}.body(env), true); code != 200 {
		t.Fatalf("到期腾位后应可登记: %d", code)
	}
	if len(env.auth.byID) != MaxExecRegistrations {
		t.Fatalf("len=%d", len(env.auth.byID))
	}
}

// ---- 重启 / CP 离线 ----

func TestExecRestartChangesInstanceIDAndInvalidatesTokens(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	_, m, hdr := env.adminReq(t, "PUT", "e", authSpec{token: "tok"}.body(env), true)
	oldID, _ := m["instanceId"].(string)
	if oldID == "" || hdr.Get(InstanceIDHeader) != oldID || oldID != env.auth.InstanceID() {
		t.Fatalf("instanceId: body=%v header=%q", m["instanceId"], hdr.Get(InstanceIDHeader))
	}
	if code, _, _ := env.call(t, "/v1/responses", "tok", reqBody); code != 200 {
		t.Fatalf("重启前: %d", code)
	}

	// "重启"：同一份配置上新进程（新 ExecAuth，登记为空）
	restarted := NewExecAuth(env.clock.Now)
	if restarted.InstanceID() == oldID {
		t.Fatal("新进程 instanceId 必须变化")
	}
	srv := httptest.NewServer(NewExecPlane(env.plane.store, restarted, ExecPlaneOptions{}))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer tok")
	resp, _ := srv.Client().Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("旧令牌在新进程应 401: %d", resp.StatusCode)
	}
}

type specOp struct {
	OperationID string         `json:"operationId"`
	Responses   map[string]any `json:"responses"`
}

// ---- 契约 ----

func TestGatewaySpecDeclaresExecEntryAndRegistration(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "contracts", "http", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]struct {
			Put    specOp `json:"put"`
			Delete specOp `json:"delete"`
		} `json:"paths"`
		ExecEntry struct {
			Routes map[string]struct {
				Responses map[string]any `json:"responses"`
			} `json:"routes"`
		} `json:"x-execution-entry"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	reg := spec.Paths["/admin/executions/{id}/authorization"]
	for name, op := range map[string]specOp{"put": reg.Put, "delete": reg.Delete} {
		if op.OperationID == "" || op.Responses["200"] == nil || op.Responses["401"] == nil {
			t.Errorf("登记路径缺 %s 或其响应", name)
		}
	}
	for _, c := range []string{"400", "409", "503"} {
		if reg.Put.Responses[c] == nil {
			t.Errorf("PUT 缺 %s 响应", c)
		}
	}
	for _, p := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"} {
		route, ok := spec.ExecEntry.Routes[p]
		if !ok {
			t.Errorf("x-execution-entry 缺路由 %s", p)
			continue
		}
		for _, c := range []string{"200", "400", "401", "403", "413", "429", "503"} {
			if route.Responses[c] == nil {
				t.Errorf("执行入口 %s 缺 %s 响应", p, c)
			}
		}
	}
	for _, field := range []string{"tokenSha256", "protocols", "models", "maxRequests", "maxConcurrent", "expiresAt"} {
		if spec.Components.Schemas["ExecAuthorization"].Properties[field] == nil {
			t.Errorf("ExecAuthorization 缺字段 %s", field)
		}
	}
}
