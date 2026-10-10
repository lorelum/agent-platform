package execproto

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Fake 是内存版 Pod 端（inputs + collector 合一）签名服务，仅供本包测试使用。
// 它走与真实组件相同的 Server 验签路径，行为通过 On* 钩子注入；
// 未设置的钩子给出成功默认值。#246 若需共享，再决定怎么共享。
type Fake struct {
	Key []byte
	URL string

	// 钩子；在 Start 之前设置。返回 Result 可用 JSONResult / ErrResult 构造。
	OnInputs  func(tgz []byte) Result
	OnStop    func() Result
	OnCollect func() Result
	OnBundle  func() Result
	OnDone    func() Result

	mu    sync.Mutex
	calls []string
	srv   *httptest.Server
	now   func() time.Time
}

// NewFake 创建（尚未监听）fake；先设置 On* 钩子再 Start。now 为 nil 时用 time.Now，
// 测试时间戳窗口时可注入。
func NewFake(key []byte, now func() time.Time) *Fake {
	f := &Fake{Key: key, now: now}
	return f
}

// Start 开始监听。
func (f *Fake) Start() *Fake {
	route := func(max int64, h func(body []byte) Result, name string) Route {
		return Route{MaxBody: max, Handle: func(_ *http.Request, body []byte) Result {
			f.mu.Lock()
			f.calls = append(f.calls, name)
			f.mu.Unlock()
			return h(body)
		}}
	}
	ok := func(v any) Result { return JSONResult(http.StatusOK, v) }
	s := &Server{Key: f.Key, Now: f.now, Routes: map[string]Route{
		PathInputs: route(256<<20, func(b []byte) Result {
			if f.OnInputs != nil {
				return f.OnInputs(b)
			}
			return ok(InputsResponse{})
		}, PathInputs),
		PathStop: route(1<<10, func([]byte) Result {
			if f.OnStop != nil {
				return f.OnStop()
			}
			return ok(StopResponse{Remaining: []int{}})
		}, PathStop),
		PathCollect: route(1<<10, func([]byte) Result {
			if f.OnCollect != nil {
				return f.OnCollect()
			}
			return ok(CollectResponse{Files: []ManifestEntry{}})
		}, PathCollect),
		PathBundle: route(1<<10, func([]byte) Result {
			if f.OnBundle != nil {
				return f.OnBundle()
			}
			return ErrResult(http.StatusConflict, CodeBundleNotReady, "no bundle", nil)
		}, PathBundle),
		PathDone: route(1<<10, func([]byte) Result {
			if f.OnDone != nil {
				return f.OnDone()
			}
			return ok(map[string]string{"status": "bye"})
		}, PathDone),
	}}
	f.srv = httptest.NewServer(s)
	f.URL = f.srv.URL
	return f
}

// Client 返回指向本 fake 的客户端。
func (f *Fake) Client() *Client {
	return &Client{BaseURL: f.URL, HTTP: f.srv.Client(), Key: f.Key, Now: f.now}
}

// Calls 返回已处理（已通过验签并分派）的端点序列副本。
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Close 关闭服务。
func (f *Fake) Close() { f.srv.Close() }
