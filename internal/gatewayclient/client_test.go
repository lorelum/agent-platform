package gatewayclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPClientRoutesAndAuth(t *testing.T) {
	var adminAuth, dataAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/config":
			adminAuth = r.Header.Get("Authorization")
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusOK)
			}
			_, _ = w.Write([]byte("{\"upstreamBaseURL\":\"https://api.example.com\",\"apiKey\":{\"configured\":true,\"fingerprint\":\"sha256:12345678…abcd\"},\"generation\":2,\"loadedAt\":\"2026-09-10T00:00:00Z\",\"confirmation\":{\"semantics\":\"persist-first\",\"resourceVersion\":\"2\"},\"persistence\":{\"status\":\"synced\",\"resourceVersion\":\"2\",\"lastError\":\"\"}}"))
		case "/v1/models":
			dataAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte("{\"data\":[{\"id\":\"model-a\"}]}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewHTTPClient(server.URL, server.URL, "fixture-value", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.GetConfig(context.Background())
	if err != nil || view.Generation != 2 || view.APIKey.Fingerprint == nil {
		t.Fatalf("config=%+v err=%v", view, err)
	}
	base := "https://api.example.com"
	key := "write-only-key"
	updated, err := client.UpdateConfig(context.Background(), ConfigUpdate{UpstreamBaseURL: &base, APIKey: &key})
	if err != nil || updated.Generation != 2 {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	models, err := client.ListModels(context.Background())
	if err != nil || string(models) != "{\"data\":[{\"id\":\"model-a\"}]}" {
		t.Fatalf("models=%s err=%v", models, err)
	}
	if adminAuth != "Bearer fixture-value" {
		t.Fatalf("admin auth=%q", adminAuth)
	}
	if dataAuth != "" {
		t.Fatalf("data request unexpectedly had auth=%q", dataAuth)
	}
}

func TestHTTPClientMissingTokenFailsClosed(t *testing.T) {
	client, err := NewHTTPClient("http://gateway-admin-v2:8081", "http://gateway:8080", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetConfig(context.Background())
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || !errors.Is(gatewayErr.Err, ErrNotConfigured) || gatewayErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPClientRejectsOversizeConfig(t *testing.T) {
	client, err := NewHTTPClient("http://gateway-admin-v2:8081", "http://gateway:8080", "fixture-value", nil)
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("x", MaxConfigBodyBytes)
	_, err = client.UpdateConfig(context.Background(), ConfigUpdate{APIKey: &large})
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Status != http.StatusBadRequest {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPClientDoesNotRetainRemoteErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("sensitive-body-should-not-appear"))
	}))
	defer server.Close()
	client, err := NewHTTPClient(server.URL, server.URL, "fixture-value", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetConfig(context.Background())
	if err == nil || strings.Contains(err.Error(), "should-not-appear") {
		t.Fatalf("err=%v", err)
	}
}

// gatewayErrorFixture 是网关管理面错误体的**真实形状**：扁平 {"code","message"}，
// 没有 CP 那种 {"error":{…}} 信封（真源 internal/gateway 的 writeError，同侧由
// TestWriteErrorBodyShape pin 住）。曾经这里写的是信封形状 → 客户端 Detail 恒空、
// live 上 409 仍只有通用文案（#164 的 live 复验暴露，属 #119 同类：fixture 自造形状
// 掩盖真实行为）。
const gatewayErrorFixture = `{"code":"upstream_group_conflict","message":"取值与预置组 \"relay-2\" 完全相同"}`
const gatewayErrorFixtureMessage = `取值与预置组 "relay-2" 完全相同`

// TestHTTPClientRemoteStatusMapping pin 远端状态 → Error.Status 的映射（#152/#156）：
// 400/404/409 透传（http 层据此返回 INVALID_ARGUMENT / UPSTREAM_ALIAS_NOT_FOUND /
// CONFLICT——409 是组操作的取值或名字冲突），401/405/5xx 保持 502；Remote 保留原值。
// live 反例：未定义别名回 502「gateway request failed」而非 404。
//
// Detail（#156 验收反馈）：只有透传状态的 message 会被留下并进错误文案——界面上要点名
// 冲突组；塌缩成 502 的状态一律不读 body，错误链不持远端报文。
func TestHTTPClientRemoteStatusMapping(t *testing.T) {
	cases := []struct {
		remote     int
		want       int
		wantDetail bool
	}{
		{http.StatusBadRequest, http.StatusBadRequest, true},
		{http.StatusNotFound, http.StatusNotFound, true},
		{http.StatusConflict, http.StatusConflict, true},
		{http.StatusUnauthorized, http.StatusBadGateway, false},
		{http.StatusMethodNotAllowed, http.StatusBadGateway, false},
		{http.StatusInternalServerError, http.StatusBadGateway, false},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.remote)
			_, _ = w.Write([]byte(gatewayErrorFixture))
		}))
		client, err := NewHTTPClient(server.URL, server.URL, "fixture-value", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		// 不经写前 GET 探测的调用：探测端点 404 另有语义（能力不支持，见 configwrites_test）。
		_, err = client.PutUpstreamGroup(context.Background(), "corp", "https://relay.example.com", "fixture-key")
		server.Close()

		var gatewayErr *Error
		if !errors.As(err, &gatewayErr) {
			t.Fatalf("remote=%d err=%v", tc.remote, err)
		}
		if gatewayErr.Status != tc.want || gatewayErr.Remote != tc.remote {
			t.Fatalf("remote=%d Status=%d Remote=%d, want Status=%d Remote=%d", tc.remote, gatewayErr.Status, gatewayErr.Remote, tc.want, tc.remote)
		}
		if tc.wantDetail {
			if gatewayErr.Detail != gatewayErrorFixtureMessage {
				t.Fatalf("remote=%d Detail=%q, want %q（网关真实形状是扁平 {code,message}）", tc.remote, gatewayErr.Detail, gatewayErrorFixtureMessage)
			}
			if !strings.Contains(err.Error(), "relay-2") {
				t.Fatalf("remote=%d 透传状态的报文原因应进错误文案: %v", tc.remote, err)
			}
			if strings.Contains(err.Error(), `"code"`) {
				t.Fatalf("remote=%d 只应留 message，原始 body 不入错误链: %v", tc.remote, err)
			}
			continue
		}
		if gatewayErr.Detail != "" || strings.Contains(err.Error(), "relay-2") {
			t.Fatalf("remote=%d 塌缩状态不应读/留远端报文: Detail=%q err=%v", tc.remote, gatewayErr.Detail, err)
		}
	}
}

func TestNewHTTPClientRejectsURLPath(t *testing.T) {
	if _, err := NewHTTPClient("http://gateway:8081/admin", "http://gateway:8080", "token", nil); err == nil {
		t.Fatal("URL path should be rejected")
	}
}
