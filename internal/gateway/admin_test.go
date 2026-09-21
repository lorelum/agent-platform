package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testAdminToken = "test-admin-token-1"

func newAdminServer(t *testing.T, fake *FakeSecretStore, mutate func(*AdminOptions)) *httptest.Server {
	t.Helper()
	var opts AdminOptions
	if mutate != nil {
		mutate(&opts)
	}
	admin := NewAdminPlane(startTestStore(t, fake), opts)
	srv := httptest.NewServer(admin.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func adminDo(t *testing.T, srv *httptest.Server, method, path, body string, auth bool) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	return resp.StatusCode, m
}

func TestAdminAuth(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)

	for name, hdr := range map[string]string{
		"无凭据":        "",
		"错误 token":   "Bearer wrong-token",
		"非 Bearer":   "Basic dXNlcjpwYXNz",
		"截断的 Bearer": "Bearer",
	} {
		req, _ := http.NewRequest("GET", srv.URL+"/admin/config", nil)
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: got %d, want 401", name, resp.StatusCode)
		}
	}
	if code, _ := adminDo(t, srv, "GET", "/admin/config", "", true); code != http.StatusOK {
		t.Fatalf("正确 token: got %d", code)
	}
	// 错误方法：白名单语义 404（不使用 ServeMux 的 405）
	if code, _ := adminDo(t, srv, "POST", "/admin/config", "{}", true); code != http.StatusNotFound {
		t.Fatalf("POST /admin/config = %d, want 404", code)
	}
	// /healthz 无需认证
	if code, m := adminDo(t, srv, "GET", "/healthz", "", false); code != http.StatusOK || m["status"] != "ok" {
		t.Fatalf("/healthz: %d %v", code, m)
	}
}

func TestAdminGetConfig(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)

	code, m := adminDo(t, srv, "GET", "/admin/config", "", true)
	if code != http.StatusOK {
		t.Fatalf("got %d", code)
	}
	if m["upstreamBaseURL"] != "http://upstream.example:3000" {
		t.Fatalf("upstreamBaseURL: %v", m["upstreamBaseURL"])
	}
	apiKey, _ := m["apiKey"].(map[string]any)
	if apiKey == nil || apiKey["configured"] != true {
		t.Fatalf("apiKey: %v", m["apiKey"])
	}
	fp, _ := apiKey["fingerprint"].(string)
	if fp != KeyFingerprint("test-upstream-key-1") {
		t.Fatalf("fingerprint: %q", fp)
	}
	if m["generation"] != float64(1) {
		t.Fatalf("generation: %v", m["generation"])
	}
	persist, _ := m["persistence"].(map[string]any)
	if persist == nil || persist["status"] != "synced" {
		t.Fatalf("persistence: %v", m["persistence"])
	}
	// key 明文绝不出现
	req, _ := http.NewRequest("GET", srv.URL+"/admin/config", nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	resp, _ := srv.Client().Do(req)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(raw), "test-upstream-key-1") {
		t.Fatal("GET /admin/config 不得回显 key 明文")
	}
}

func TestAdminPutConfigFieldSemantics(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)

	for name, body := range map[string]string{
		"空对象（幂等）":      `{}`,
		"null 字段（幂等）":  `{"upstreamBaseURL": null, "apiKey": null}`,
		"空字符串 apiKey":  `{"apiKey": ""}`,
		"空字符串 baseURL": `{"upstreamBaseURL": ""}`,
		"非字符串类型":       `{"apiKey": 123}`,
		"未知字段":         `{"unknown": "x"}`,
		"URL 带 path":   `{"upstreamBaseURL": "http://h:3000/v1"}`,
		"非法 JSON":      `not-json`,
		"顶层 null（非对象）": `null`,
	} {
		code, m := adminDo(t, srv, "PUT", "/admin/config", body, true)
		want := http.StatusOK
		if name != "空对象（幂等）" && name != "null 字段（幂等）" {
			want = http.StatusBadRequest
		}
		if code != want {
			t.Errorf("%s: got %d, want %d（body=%s）", name, code, want, body)
		}
		if code == http.StatusBadRequest && m["code"] != "invalid_argument" {
			t.Errorf("%s: 错误码 %v", name, m["code"])
		}
	}
	_, m := adminDo(t, srv, "GET", "/admin/config", "", true)
	if m["generation"] != float64(1) {
		t.Fatalf("全部幂等/拒绝后 generation 不应变: %v", m["generation"])
	}
}

func TestAdminPutChangeAccepted(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)

	code, m := adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "test-upstream-key-2"}`, true)
	if code != http.StatusAccepted {
		t.Fatalf("有效变更应 202, got %d（%v）", code, m)
	}
	if m["generation"] != float64(2) {
		t.Fatalf("generation: %v", m["generation"])
	}
	apiKey, _ := m["apiKey"].(map[string]any)
	if fp, _ := apiKey["fingerprint"].(string); fp != KeyFingerprint("test-upstream-key-2") {
		t.Fatalf("响应指纹应反映新 key: %q", fp)
	}
	// 写回完成后 synced；幂等重放 200 且不 bump
	eventually(t, "写回完成", func() bool {
		_, m := adminDo(t, srv, "GET", "/admin/config", "", true)
		p, _ := m["persistence"].(map[string]any)
		return p != nil && p["status"] == "synced"
	})
	code, m = adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "test-upstream-key-2"}`, true)
	if code != http.StatusOK || m["generation"] != float64(2) {
		t.Fatalf("幂等重放应 200/gen 不变: %d %v", code, m["generation"])
	}
	data, rv, _ := fake.Get(t.Context())
	if rv != "2" || string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-2" {
		t.Fatalf("Secret: rv=%s key=%q", rv, data.Fields[SecretKeyUpstreamAPIKey])
	}
}

func TestAdminPutPendingWindow(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.OnPatchEnter = make(chan struct{}, 1)
	fake.BlockPatch = make(chan struct{})
	srv := newAdminServer(t, fake, nil)

	code, m := adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "test-upstream-key-2"}`, true)
	if code != http.StatusAccepted {
		t.Fatalf("got %d", code)
	}
	persist, _ := m["persistence"].(map[string]any)
	if persist == nil || persist["status"] != "pending" {
		t.Fatalf("202 响应应表达 pending（不得伪装已持久化）: %v", m["persistence"])
	}
	close(fake.BlockPatch)
	eventually(t, "写回完成转 synced", func() bool {
		_, m := adminDo(t, srv, "GET", "/admin/config", "", true)
		p, _ := m["persistence"].(map[string]any)
		return p != nil && p["status"] == "synced"
	})
}

func TestAdminPutPatchFailureObservable(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextPatch(errors.New("patch 网络错误"))
	srv := newAdminServer(t, fake, nil)

	if code, _ := adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "test-upstream-key-2"}`, true); code != http.StatusAccepted {
		t.Fatal("受理仍是 202（内存已生效）")
	}
	eventually(t, "失败可观测", func() bool {
		_, m := adminDo(t, srv, "GET", "/admin/config", "", true)
		p, _ := m["persistence"].(map[string]any)
		return p != nil && p["status"] == "failed"
	})
	_, m := adminDo(t, srv, "GET", "/admin/config", "", true)
	p, _ := m["persistence"].(map[string]any)
	if le, _ := p["lastError"].(string); le == "" {
		t.Fatal("failed 状态必须携带非敏感 lastError")
	}
	// admin-token 不可经 PUT 修改：字段不在契约，属未知字段
	if code, _ := adminDo(t, srv, "PUT", "/admin/config", `{"adminToken": "x"}`, true); code != http.StatusBadRequest {
		t.Fatalf("adminToken 应作为未知字段拒绝: %d", code)
	}
}

func TestAdminHealthCache(t *testing.T) {
	var probes int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&probes, 1)
		if r.URL.Path != "/v1/models" || r.Method != "GET" {
			t.Errorf("probe 目标应为 GET /v1/models: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-upstream-key-1" && r.Header.Get("Authorization") != "Bearer test-upstream-key-2" {
			t.Error("probe 应携带当前快照的上游 key")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	srv := newAdminServer(t, fake, func(o *AdminOptions) { o.HealthTTL = 60 * time.Millisecond })

	// 首次：真探测，cached=false
	code, m := adminDo(t, srv, "GET", "/admin/health", "", true)
	if code != http.StatusOK || m["status"] != "ok" || m["cached"] != false {
		t.Fatalf("首次: %d %v", code, m)
	}
	// TTL 内：缓存命中，不重复探测
	if code, m := adminDo(t, srv, "GET", "/admin/health", "", true); code != 200 || m["cached"] != true {
		t.Fatalf("缓存: %d %v", code, m)
	}
	if n := atomic.LoadInt32(&probes); n != 1 {
		t.Fatalf("TTL 内不应重复探测: %d", n)
	}
	// TTL 过期：重新探测
	time.Sleep(80 * time.Millisecond)
	if _, m := adminDo(t, srv, "GET", "/admin/health", "", true); m["cached"] != false {
		t.Fatalf("TTL 过期应重新探测: %v", m)
	}
	if n := atomic.LoadInt32(&probes); n != 2 {
		t.Fatalf("探测次数: %d", n)
	}
	// generation 变化 → 缓存立即失效（key 变更不影响上游连通性，但仍需重探）
	adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "test-upstream-key-2"}`, true)
	_, m2 := adminDo(t, srv, "GET", "/admin/health", "", true)
	if m2["cached"] != false {
		t.Fatalf("配置切换应使旧缓存失效: %v", m2)
	}
	if n := atomic.LoadInt32(&probes); n != 3 {
		t.Fatalf("失效后应重新探测: %d", n)
	}
	if g, _ := m2["configGeneration"].(float64); g != 2 {
		t.Fatalf("configGeneration: %v", m2["configGeneration"])
	}
}

func TestAdminHealthUpstreamErrorSanitized(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "secret-bearing upstream error body", http.StatusBadGateway)
	}))
	upURL := up.URL
	up.Close() // 上游不可达场景

	fake := NewFakeSecretStore(upstreamFields(upURL))
	srv := newAdminServer(t, fake, func(o *AdminOptions) { o.ProbeTimeout = 500 * time.Millisecond })

	code, m := adminDo(t, srv, "GET", "/admin/health", "", true)
	if code != http.StatusServiceUnavailable || m["status"] != "upstream-error" {
		t.Fatalf("上游不可达: %d %v", code, m)
	}
	// 503 响应脱敏：不含 key、不含完整上游 URL
	if d, _ := m["detail"].(string); strings.Contains(d, "test-upstream-key") || strings.Contains(d, upURL) {
		t.Fatalf("detail 泄露敏感信息: %q", d)
	}
}

// TestAdminHealthReachableTolerance（评审 F4 定稿）：health = 链路可达语义——
// 拿到 HTTP 响应即证明 DNS+TCP+TLS 通。/v1/models 是探测路径而非能力证明：
// 401/403/404 判 ok（detail 说明原因），/v1/responses 可用性以数据面实测为准；
// 5xx 与其余 4xx 仍判 upstream-error。
func TestAdminHealthReachableTolerance(t *testing.T) {
	for _, tc := range []struct {
		name       string
		upCode     int
		wantOK     bool
		wantDetail string
	}{
		{"2xx ok", 200, true, ""},
		{"401 可达", 401, true, "链路可达"},
		{"403 可达", 403, true, "链路可达"},
		{"404 可达（上游不提供 models）", 404, true, "链路可达"},
		{"429 判失败", 429, false, "上游返回 HTTP 429"},
		{"500 判失败", 500, false, "上游返回 HTTP 500"},
		{"502 判失败", 502, false, "上游返回 HTTP 502"},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.upCode)
		}))
		fake := NewFakeSecretStore(upstreamFields(up.URL))
		srv := newAdminServer(t, fake, nil)

		code, m := adminDo(t, srv, "GET", "/admin/health", "", true)
		up.Close()

		wantHTTP := http.StatusOK
		wantStatus := "ok"
		if !tc.wantOK {
			wantHTTP = http.StatusServiceUnavailable
			wantStatus = "upstream-error"
		}
		if code != wantHTTP || m["status"] != wantStatus {
			t.Errorf("%s: got HTTP %d status=%v, want %d %q", tc.name, code, m["status"], wantHTTP, wantStatus)
			continue
		}
		d, _ := m["detail"].(string)
		if tc.wantDetail != "" && !strings.Contains(d, tc.wantDetail) {
			t.Errorf("%s: detail 应含 %q, got %q", tc.name, tc.wantDetail, d)
		}
	}
}

func TestAdminProbeForcesFresh(t *testing.T) {
	var probes int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&probes, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	srv := newAdminServer(t, fake, nil)

	adminDo(t, srv, "GET", "/admin/health", "", true) // 建立缓存
	code, m := adminDo(t, srv, "POST", "/admin/probe", "", true)
	if code != http.StatusOK || m["cached"] != false {
		t.Fatalf("probe 强制探测: %d %v", code, m)
	}
	if n := atomic.LoadInt32(&probes); n != 2 {
		t.Fatalf("probe 不应走缓存: %d", n)
	}
	// probe 结果回填缓存
	if _, m := adminDo(t, srv, "GET", "/admin/health", "", true); m["cached"] != true {
		t.Fatalf("probe 结果应回填缓存: %v", m)
	}
}

func TestAdminProbeTimeoutBounded(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	fake := NewFakeSecretStore(upstreamFields(up.URL))
	srv := newAdminServer(t, fake, func(o *AdminOptions) { o.ProbeTimeout = 50 * time.Millisecond })

	start := time.Now()
	code, m := adminDo(t, srv, "POST", "/admin/probe", "", true)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("探测超时: %d %v", code, m)
	}
	if d := time.Since(start); d > 250*time.Millisecond {
		t.Fatalf("probe 必须受独立短超时约束: %v", d)
	}
}

func TestAdminOverlongPutBody(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, func(o *AdminOptions) { o.MaxUpdateBytes = 64 })
	code, _ := adminDo(t, srv, "PUT", "/admin/config", `{"apiKey": "`+strings.Repeat("k", 128)+`"}`, true)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限 PUT body: %d", code)
	}
}

// TestWriteErrorBodyShape pin 管理面错误体形状 = 扁平 `{"code","message"}`，**没有**
// `{"error":{…}}` 信封。跨仓依赖方：control-plane 的 gatewayclient.readRemoteDetail
// 按这个形状取 message 拼进对外 409 文案（#164）——形状一改，那边会静默拿到空串，
// 界面上就只剩通用文案（live 踩过：客户端曾按信封解析）。
func TestWriteErrorBodyShape(t *testing.T) {
	const message = `取值与预置组 "relay-2" 完全相同`
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusConflict, "upstream_group_conflict", message)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body=%s err=%v", rec.Body.String(), err)
	}
	if len(body) != 2 || body["code"] != "upstream_group_conflict" || body["message"] != message {
		t.Fatalf("错误体不再是扁平 {code,message}（会打破 gatewayclient.readRemoteDetail）: %s", rec.Body.String())
	}
}

// #183 P4：GET /admin/metrics 只读计数端点——鉴权同 /admin/*（Bearer admin-token），
// 响应为全字段非负整数快照，不含任何配置值/密钥（契约 openapi/gateway.yaml MetricsView）。
func TestAdminMetricsEndpoint(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)

	// 未带 token → 401（白名单内路径，不落 404）
	if code, _ := adminDo(t, srv, "GET", "/admin/metrics", "", false); code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: %d", code)
	}
	// 错误方法 → 404（白名单外路径/方法语义）
	if code, _ := adminDo(t, srv, "POST", "/admin/metrics", "{}", true); code != http.StatusNotFound {
		t.Fatalf("错误方法应 404: %d", code)
	}
	// 带 token → 200 + 七字段计数快照
	code, body := adminDo(t, srv, "GET", "/admin/metrics", "", true)
	if code != http.StatusOK {
		t.Fatalf("status=%d", code)
	}
	for _, k := range []string{"generation", "switchAdmin", "switchSecretWatch", "watchReconnects", "watchErrors", "writebackFailures", "relistOverwrites"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("metrics 响应缺字段 %q: %v", k, body)
		}
	}
	if len(body) != 7 {
		t.Fatalf("metrics 响应应恰为 7 个计数字段（不携带配置值）: %v", body)
	}
}
