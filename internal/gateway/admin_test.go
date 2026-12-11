package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testAdminToken = "test-admin-token-1"

func newAdminServer(t *testing.T, fake *FakeSecretStore, mutate func(*AdminOptions)) *httptest.Server {
	t.Helper()
	opts := AdminOptions{Exec: NewExecAuth(nil)}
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
	if code, _ := adminDo(t, srv, "PUT", "/admin/config", `{}`, true); code != http.StatusNotFound {
		t.Fatalf("retired config write: %d", code)
	}
	if code, _ := adminDo(t, srv, "POST", "/admin/upstreams/corp/activate", "", true); code != http.StatusNotFound {
		t.Fatalf("retired activation: %d", code)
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
	if m["upstreamBaseURL"] != "http://upstream.infra-prod.svc:3000" {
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
		code, m := adminDo(t, srv, "PUT", "/admin/protocols/responses/config", body, true)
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

	code, m := adminDo(t, srv, "PUT", "/admin/protocols/responses/config", `{"apiKey": "test-upstream-key-2"}`, true)
	if code != http.StatusOK {
		t.Fatalf("有效变更应 200, got %d（%v）", code, m)
	}
	if m["generation"] != float64(2) {
		t.Fatalf("generation: %v", m["generation"])
	}
	p, _ := m["persistence"].(map[string]any)
	c, _ := m["confirmation"].(map[string]any)
	if p["status"] != "synced" || c["semantics"] != "persist-first" || c["resourceVersion"] != "2" {
		t.Fatalf("not confirmed: %v", m)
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
	code, m = adminDo(t, srv, "PUT", "/admin/protocols/responses/config", `{"apiKey": "test-upstream-key-2"}`, true)
	if code != http.StatusOK || m["generation"] != float64(2) {
		t.Fatalf("幂等重放应 200/gen 不变: %d %v", code, m["generation"])
	}
	data, rv, _ := fake.Get(t.Context())
	if rv != "2" || string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-2" {
		t.Fatalf("Secret: rv=%s key=%q", rv, data.Fields[SecretKeyUpstreamAPIKey])
	}
}

func TestAdminPutPatchFailureObservable(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextPatch(ErrSecretWriteRejected)
	srv := newAdminServer(t, fake, nil)
	code, body := adminDo(t, srv, "PUT", "/admin/protocols/responses/config", `{"apiKey":"test-upstream-key-2"}`, true)
	if code != 503 || body["code"] != "config_write_rejected" {
		t.Fatalf("code=%d body=%v", code, body)
	}
	_, current := adminDo(t, srv, "GET", "/admin/config", "", true)
	if current["generation"] != float64(1) {
		t.Fatal("rejected write changed generation")
	}
	if code, _ := adminDo(t, srv, "PUT", "/admin/protocols/responses/config", `{"adminToken":"x"}`, true); code != 400 {
		t.Fatalf("adminToken not rejected: %d", code)
	}
}

func TestAdminOverlongPutBody(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, func(o *AdminOptions) { o.MaxUpdateBytes = 64 })
	code, _ := adminDo(t, srv, "PUT", "/admin/protocols/responses/config", `{"apiKey": "`+strings.Repeat("k", 128)+`"}`, true)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限 PUT body: %d", code)
	}
}

type failedAdminBody struct {
	read func() error
}

func (b failedAdminBody) Read([]byte) (int, error) { return 0, b.read() }
func (failedAdminBody) Close() error               { return nil }

func TestAdminBodyReadFailures(t *testing.T) {
	for method, path := range map[string]string{http.MethodPut: "/admin/protocols/responses/config", http.MethodPost: "/admin/upstreams/relay"} {
		t.Run(path, func(t *testing.T) {
			fake := NewFakeSecretStore(testFields())
			store := startTestStore(t, fake)
			handler := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil), MaxUpdateBytes: 64}).Handler()
			before := store.Load()
			_, beforeRV, err := fake.Get(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name   string
				body   func(context.CancelFunc) io.ReadCloser
				status int
				code   string
			}{
				{"oversize", func(context.CancelFunc) io.ReadCloser {
					return io.NopCloser(strings.NewReader(strings.Repeat("x", 65)))
				}, 413, "payload_too_large"},
				{"read_error", func(context.CancelFunc) io.ReadCloser {
					return failedAdminBody{func() error { return io.ErrUnexpectedEOF }}
				}, 400, "invalid_argument"},
				{"canceled", func(cancel context.CancelFunc) io.ReadCloser {
					return failedAdminBody{func() error { cancel(); return io.ErrUnexpectedEOF }}
				}, 200, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					req := httptest.NewRequest(method, path, tc.body(cancel)).WithContext(ctx)
					req.Header.Set("Authorization", "Bearer "+testAdminToken)
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, req)
					if tc.code == "" {
						if w.Code != tc.status || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" {
							t.Fatalf("canceled handler wrote a response: %d %s", w.Code, w.Body.String())
						}
					} else {
						var result map[string]string
						if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != tc.status || result["code"] != tc.code {
							t.Fatalf("response %d %s (decode: %v)", w.Code, w.Body.String(), err)
						}
					}
					if store.Load() != before {
						t.Fatal("body read failure changed configuration")
					}
					if _, rv, err := fake.Get(context.Background()); err != nil || rv != beforeRV {
						t.Fatalf("body read failure affected persistence, resource version %q → %q: %v", beforeRV, rv, err)
					}
				})
			}
		})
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
