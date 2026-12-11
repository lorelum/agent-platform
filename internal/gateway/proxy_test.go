package gateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// captureRT：记录出站请求。可选：首请求阻塞（在途快照测试）、恒错（重放计数）。
type captureRT struct {
	mu         sync.Mutex
	captured   []*http.Request
	blockFirst chan struct{}
	err        error
}

func (rt *captureRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.captured = append(rt.captured, req)
	block := rt.blockFirst != nil && len(rt.captured) == 1
	rt.mu.Unlock()
	if block {
		<-rt.blockFirst
	}
	if rt.err != nil {
		return nil, rt.err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    req,
	}, nil
}

func (rt *captureRT) count() int { rt.mu.Lock(); defer rt.mu.Unlock(); return len(rt.captured) }

func (rt *captureRT) at(i int) *http.Request {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.captured[i]
}

// opaqueReader 隐藏 Len()，迫使 http client 用 chunked 编码（无 Content-Length）。
type opaqueReader struct{ r io.Reader }

func (o opaqueReader) Read(p []byte) (int, error) { return o.r.Read(p) }

func TestDataPlaneRouteWhitelist(t *testing.T) {
	rt := &captureRT{}
	fake := NewFakeSecretStore(testFields())
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{Transport: rt, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()
	client := srv.Client()

	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/models"},          // 已知路径错误方法 → 404（白名单语义）
		{"GET", "/v1/responses"},        // 同上
		{"POST", "/v1/responses/"},      // 尾斜杠 → 404
		{"DELETE", "/v1/responses"},     // 未注册方法 → 404
		{"GET", "/health"},              // v2 白名单下无 /health（切换后探针走 :8081/healthz）
		{"GET", "/"},                    // 兜底 → 404
		{"GET", "/v1/chat/completions"}, // 已知路径错误方法 → 404
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
	if n := rt.count(); n != 0 {
		t.Fatalf("白名单外请求不应触达上游, got %d", n)
	}
}

func TestInflightKeepsOldSnapshot(t *testing.T) {
	gate := make(chan struct{})
	rt := &captureRT{blockFirst: gate}
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	dp := NewDataPlane(store, DataPlaneOptions{Transport: rt, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	type result struct {
		resp *http.Response
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", strings.NewReader("{}"))
		resp, err := srv.Client().Do(req)
		resCh <- result{resp, err}
	}()
	eventually(t, "请求 A 进入传输层", func() bool { return rt.count() == 1 })

	// 配置切换（URL+key 同时换）
	newURL := "http://upstream2.example:3000"
	if _, err := store.ApplyConfirmed(context.Background(), ProtocolResponses, &newURL, ptr("test-upstream-key-2")); err != nil {
		t.Fatal(err)
	}

	// 请求 B：新配置
	reqB, _ := http.NewRequest("POST", srv.URL+"/v1/responses", nil)
	respB, err := srv.Client().Do(reqB)
	if err != nil {
		t.Fatal(err)
	}
	respB.Body.Close()
	outB := rt.at(1)
	if outB.URL.Host != "upstream2.example:3000" || outB.Header.Get("Authorization") != "Bearer test-upstream-key-2" {
		t.Fatalf("新请求应使用新配置: host=%s auth=%q", outB.URL.Host, outB.Header.Get("Authorization"))
	}

	// 放行 A：旧配置完成
	close(gate)
	res := <-resCh
	if res.err != nil {
		t.Fatal(res.err)
	}
	res.resp.Body.Close()
	outA := rt.at(0)
	if outA.URL.Host != "upstream.infra-prod.svc:3000" || outA.Header.Get("Authorization") != "Bearer test-upstream-key-1" {
		t.Fatalf("在途请求必须持旧快照完成: host=%s auth=%q", outA.URL.Host, outA.Header.Get("Authorization"))
	}
	// POST 不可重放（GetBody == nil 是 net/http Transport 重放的必要条件）
	if outA.GetBody != nil || outB.GetBody != nil {
		t.Fatal("出站 POST 不得设置 GetBody（避免 Transport 自动重放）")
	}
}

func TestNoRetryOnUpstreamFailure(t *testing.T) {
	rt := &captureRT{err: errors.New("upstream unreachable")}
	fake := NewFakeSecretStore(testFields())
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{Transport: rt, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", strings.NewReader("{}"))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("上游失败应 502, got %d", resp.StatusCode)
	}
	var e map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e["code"] != "upstream_unavailable" {
		t.Fatalf("错误信封: %v %v", e, err)
	}
	if n := rt.count(); n != 1 {
		t.Fatalf("一次失败只允许一次上游请求（零重放）, got %d", n)
	}
}

func TestBodyLimitContentLengthPrecheck(t *testing.T) {
	rt := &captureRT{}
	fake := NewFakeSecretStore(testFields())
	store, err := StartStore(context.Background(), fake, StoreOptions{
		MaxBodyBytes: 64, PatchTimeout: time.Second, // :3000 字段，走生产端口矩阵
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dp := NewDataPlane(store, DataPlaneOptions{Transport: rt, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", strings.NewReader(strings.Repeat("x", 128)))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("CL 超限应 413, got %d", resp.StatusCode)
	}
	var e map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if e["code"] != "payload_too_large" {
		t.Fatalf("错误码: %v", e)
	}
	if n := rt.count(); n != 0 {
		t.Fatalf("CL 预检必须在建立上游请求前拒绝, 上游被请求 %d 次", n)
	}
}

func TestBodyLimitChunkedFallback(t *testing.T) {
	var got int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		atomic.StoreInt64(&got, n)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	fake := NewFakeSecretStore(map[string]string{
		SecretKeyUpstreamBaseURL: up.URL,
		SecretKeyUpstreamAPIKey:  "test-upstream-key-1",
		SecretKeyAdminToken:      "test-admin-token-1",
	})
	store, err := StartStore(context.Background(), fake, StoreOptions{
		MaxBodyBytes: 64, PatchTimeout: time.Second,
		Matrix: UpstreamMatrixPolicy{Permissive: true}, // httptest 随机端口上游
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dp := NewDataPlane(store, DataPlaneOptions{IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", opaqueReader{strings.NewReader(strings.Repeat("x", 128))})
	resp, err := srv.Client().Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatal("超限 chunked 请求不应成功")
		}
	} // err != nil（连接被截断）也符合预期
	eventually(t, "上游收到部分 body", func() bool { return atomic.LoadInt64(&got) > 0 })
	if n := atomic.LoadInt64(&got); n >= 128 {
		t.Fatalf("上游不应收到完整 body: %d", n)
	}
}

func TestSSEFirstChunkFlushedAndNoTotalLimit(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		fl.Flush()
		time.Sleep(400 * time.Millisecond) // 超过任何合理首字节预算
		_, _ = io.WriteString(w, "data: chunk2\n\n")
		fl.Flush()
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{HeaderTimeout: 2 * time.Second, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "chunk1") {
		t.Fatalf("首块: %q err=%v", line, err)
	}
	if d := time.Since(start); d >= 350*time.Millisecond {
		t.Fatalf("SSE 首块未及时下发（proxy_buffering off 语义）: %v", d)
	}
	rest, err := io.ReadAll(br)
	if err != nil || !strings.Contains(string(rest), "chunk2") {
		t.Fatalf("流式响应无总时长上限，第二块应完整到达: %q err=%v", rest, err)
	}
}

func TestUpstreamHTTP2NegotiationAndSSEFallback(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		upstreamH2, attemptH2 bool
		wantProto             string
	}{
		{"current_transport", true, false, "HTTP/1.1"},
		{"candidate_h2", true, true, "HTTP/2.0"},
		{"candidate_h1_fallback", false, true, "HTTP/1.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const frame = "data: chunk\n\n"
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			advance := make(chan struct{})
			proto := make(chan string, 1)
			up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proto <- r.Proto
				w.Header().Set("Content-Type", "text/event-stream")
				for range 2 {
					io.WriteString(w, frame)
					w.(http.Flusher).Flush()
					select {
					case <-advance:
					case <-r.Context().Done():
						return
					}
				}
			}))
			up.EnableHTTP2 = tc.upstreamH2
			up.StartTLS()
			defer up.Close()
			dp := NewDataPlane(startTestStore(t, NewFakeSecretStore(upstreamFields(up.URL))), DataPlaneOptions{IdleTimeout: time.Second})
			tr := dp.transport.(*idleWatchRT).base.(*http.Transport)
			roots := x509.NewCertPool()
			roots.AddCert(up.Certificate())
			tr.TLSClientConfig = &tls.Config{RootCAs: roots}
			if tc.attemptH2 {
				tr.ForceAttemptHTTP2 = true
			}
			defer tr.CloseIdleConnections()
			srv := httptest.NewServer(dp)
			defer srv.Close()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("proxy status: %d", resp.StatusCode)
			}
			if got := <-proto; got != tc.wantProto {
				t.Fatalf("negotiated %s, want %s", got, tc.wantProto)
			} else {
				t.Logf("negotiated %s", got)
			}
			for i := range 2 {
				chunk := make([]byte, len(frame))
				if _, err := io.ReadFull(resp.Body, chunk); err != nil || string(chunk) != frame {
					t.Fatalf("frame %d: %q %v", i, chunk, err)
				}
				select {
				case advance <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if _, err := io.ReadAll(resp.Body); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIdleWatchdogCutsStalledStream(t *testing.T) {
	released := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		fl.Flush()
		select { // 停滞：既不结束也不发字节
		case <-released:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: chunk2\n\n")
	}))
	defer up.Close()
	defer close(released)

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{IdleTimeout: 100 * time.Millisecond, HeaderTimeout: 2 * time.Second})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, "chunk1") {
		t.Fatalf("第一块应正常: %q err=%v", line, err)
	}
	if _, err := br.ReadString('\n'); err != nil { // chunk1 的空行（SSE 帧尾）
		t.Fatalf("帧尾空行应可读: %v", err)
	}
	if _, err := br.ReadString('\n'); err == nil {
		t.Fatal("停滞流应被 idle watchdog 截断")
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("截断应远早于上游停滞时长: %v", d)
	}
}

func TestResponseHeaderTimeout(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{HeaderTimeout: 100 * time.Millisecond})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("响应头超时应 504, got %d", resp.StatusCode)
	}
	var e map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e["code"] != "upstream_timeout" {
		t.Fatalf("错误信封: %v %v", e, err)
	}
}

// TestTLSHandshakeTimeout（评审 R4 F1）：上游 TCP 建连后不完成 TLS 握手——
// ResponseHeaderTimeout（握手后才起算）无法兜底，必须有独立的握手超时并
// 映射为 504 upstream_timeout（短注入值验证，不真实等待）。
func TestTLSHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// 收下连接但永不发送 ServerHello（握手套接字停滞）
			go func() { time.Sleep(5 * time.Second); c.Close() }()
		}
	}()

	fake := NewFakeSecretStore(upstreamFields("https://" + ln.Addr().String()))
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{
		HeaderTimeout:       5 * time.Second, // 远大于握手超时——证明起作用的是握手超时
		TLSHandshakeTimeout: 150 * time.Millisecond,
	})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/responses", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("TLS 握手超时应 504, got %d", resp.StatusCode)
	}
	var e map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e["code"] != "upstream_timeout" {
		t.Fatalf("错误信封: %v %v", e, err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("应由握手超时快速返回（而非等到 HeaderTimeout/DialTimeout 兜底）, took %v", elapsed)
	}
}

// TestDataPlaneOptionsTLSDefault：握手超时默认随 DialTimeout（非零），
// 显式值不被覆盖。
func TestDataPlaneOptionsTLSDefault(t *testing.T) {
	o := DataPlaneOptions{}
	o.applyDefaults()
	if o.TLSHandshakeTimeout != o.DialTimeout || o.TLSHandshakeTimeout <= 0 {
		t.Fatalf("默认握手超时应随 DialTimeout 且非零: tls=%v dial=%v", o.TLSHandshakeTimeout, o.DialTimeout)
	}
	o2 := DataPlaneOptions{DialTimeout: 3 * time.Second, TLSHandshakeTimeout: time.Second}
	o2.applyDefaults()
	if o2.TLSHandshakeTimeout != time.Second {
		t.Fatalf("显式握手超时不应被覆盖: %v", o2.TLSHandshakeTimeout)
	}
}

func TestClientDisconnectCancelsUpstream(t *testing.T) {
	upCanceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(upCanceled)
		case <-time.After(5 * time.Second):
		}
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	dp := NewDataPlane(startTestStore(t, fake), DataPlaneOptions{IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/responses", nil)
	go func() {
		resp, err := srv.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-upCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("客户端断开应取消上游请求")
	}
}

func upstreamFields(origin string) map[string]string {
	return map[string]string{
		SecretKeyUpstreamBaseURL: origin,
		SecretKeyUpstreamAPIKey:  "test-upstream-key-1",
		SecretKeyAdminToken:      "test-admin-token-1",
	}
}

// :8080 三协议 POST 各走自己的槽；入站凭据（Bearer/x-api-key/Proxy-Authorization）全部丢弃，
// 上游凭据按协议注入：responses/chat 用 Bearer，messages 用 x-api-key。
func TestDataPlaneProtocolRoutesUseOwnSlotAndRewriteCredentials(t *testing.T) {
	rt := &captureRT{}
	fields := testFields()
	fields["chat-upstream-base-url"] = "http://chat.example:3000"
	fields["chat-upstream-api-key"] = "chat-key"
	fields["messages-upstream-base-url"] = "http://messages.example:3000"
	fields["messages-upstream-api-key"] = "messages-key"
	dp := NewDataPlane(startTestStore(t, NewFakeSecretStore(fields)), DataPlaneOptions{Transport: rt, IdleTimeout: 0})
	srv := httptest.NewServer(dp)
	defer srv.Close()

	for _, tc := range []struct {
		path, host, header, value string
	}{
		{"/v1/responses?a=b&c=d", "upstream.infra-prod.svc:3000", "Authorization", "Bearer test-upstream-key-1"},
		{"/v1/chat/completions", "chat.example:3000", "Authorization", "Bearer chat-key"},
		{"/v1/messages", "messages.example:3000", "x-api-key", "messages-key"},
	} {
		req, _ := http.NewRequest("POST", srv.URL+tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer client-junk")
		req.Header.Set("x-api-key", "client-junk")
		req.Header.Set("Proxy-Authorization", "Basic client-junk")
		req.Host = "evil.example"
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		out := rt.at(rt.count() - 1)
		if out.URL.Scheme != "http" || out.URL.Host != tc.host || out.Host != tc.host ||
			out.URL.Path != req.URL.Path || out.URL.RawQuery != req.URL.RawQuery ||
			len(out.Header.Values(tc.header)) != 1 || out.Header.Get(tc.header) != tc.value {
			t.Fatalf("%s: host=%s %s=%q", tc.path, out.URL.Host, tc.header, out.Header.Get(tc.header))
		}
		for _, h := range []string{"Authorization", "x-api-key", "Proxy-Authorization", "X-Forwarded-For"} {
			if h != tc.header && out.Header.Get(h) != "" {
				t.Fatalf("%s: 凭据头 %s 泄漏到上游", tc.path, h)
			}
		}
	}
}
