package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
)

// TestUpstreamGroupConflictReachesClientDetail 让网关与 control-plane 的 gatewayclient
// **真碰一次面**：真 AdminPlane handler + 真 Store + 真客户端。
//
// 两侧各自的 pin（本包 TestWriteErrorBodyShape、gatewayclient 的
// TestHTTPClientRemoteStatusMapping）都可能在对方改动时各自仍然自洽——历史上正是如此：
// 客户端按 `{"error":{…}}` 信封解析，网关发扁平 `{"code","message"}`，两套测试各自全绿
// 而线上 Detail 恒空、409 只剩通用文案（#165；与 #119「自造 stub 掩盖真实行为」同源）。
// 这条端到端断言是唯一把「网关实际发的形状」与「客户端实际解析」绑在一起的检查。
func TestUpstreamGroupConflictReachesClientDetail(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)
	client, err := gatewayclient.NewHTTPClient(srv.URL, srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	ctx := context.Background()
	if _, err := client.PutUpstreamGroup(ctx, "relay-a", "https://relay.example.com", "relay-key-a"); err != nil {
		t.Fatalf("建 relay-a: %v", err)
	}
	// 不同别名、整对取值与 relay-a 相同 → 网关 409（冲突判定在写之前，不会落东西）
	_, err = client.PutUpstreamGroup(ctx, "relay-b", "https://relay.example.com", "relay-key-a")
	var gatewayErr *gatewayclient.Error
	if !errors.As(err, &gatewayErr) {
		t.Fatalf("整对取值重复应报冲突, got %v", err)
	}
	if gatewayErr.Status != http.StatusConflict {
		t.Fatalf("Status=%d, want %d", gatewayErr.Status, http.StatusConflict)
	}
	if !strings.Contains(gatewayErr.Detail, `"relay-a"`) {
		t.Fatalf("Detail 应点名冲突组 relay-a（客户端解析网关实际 body）: %q", gatewayErr.Detail)
	}
}

// 旧 CP 的严格解码（DisallowUnknownFields 的 gatewayclient 视图）读写新网关的旧端点：
// 新槽已配置且命中预置组时，/admin/config 与 /admin/upstreams 也不出现新字段，
// 且只代表 responses 槽（ADR 0021 §4）——新旧 CP/网关任意组合可互通。
func TestLegacyEndpointsStayStrictDecodable(t *testing.T) {
	fields := presetFields()
	fields["chat-upstream-base-url"] = fields[PresetBaseURLKey("corp")]
	fields["chat-upstream-api-key"] = fields[PresetAPIKeyKey("corp")]
	srv := newAdminServer(t, NewFakeSecretStore(fields), nil)
	client, err := gatewayclient.NewHTTPClient(srv.URL, srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.GetConfig(context.Background())
	if err != nil || view.UpstreamBaseURL != "http://upstream.example:3000" || *view.APIKey.Fingerprint != KeyFingerprint("test-upstream-key-1") {
		t.Fatalf("GET /admin/config: %+v %v", view, err)
	}
	groups, err := client.ListUpstreams(context.Background())
	if err != nil || len(groups.Groups) != 1 || groups.ActiveAlias != nil {
		t.Fatalf("GET /admin/upstreams（responses 不命中 corp）: %+v %v", groups, err)
	}
	view, err = client.UpdateConfig(context.Background(), gatewayclient.ConfigUpdate{APIKey: ptr("test-upstream-key-2")})
	if err != nil || view.Generation != 2 || *view.APIKey.Fingerprint != KeyFingerprint("test-upstream-key-2") {
		t.Fatalf("PUT /admin/config: %+v %v", view, err)
	}
}

// 新 CP 对接旧网关：按协议端点不存在（旧白名单 404），客户端明确报能力不支持，
// 不回落 /admin/config——responses 槽在网关内存与 Secret 中都未被改写。
func TestProtocolClientAgainstOldGatewayNeverWritesResponses(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	handler := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(ExecAuthOptions{})}).Handler()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/protocols/") {
			writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(old.Close)
	client, err := gatewayclient.NewHTTPClient(old.URL, old.URL, testAdminToken, old.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"get": func() error { _, err := client.GetProtocolConfig(ctx, "responses"); return err },
		"put": func() error {
			_, err := client.UpdateProtocolConfig(ctx, "responses", gatewayclient.ConfigUpdate{APIKey: ptr("test-new-key")})
			return err
		},
		"activate": func() error { _, err := client.ActivateProtocolUpstream(ctx, "responses", "corp"); return err },
	} {
		var gatewayErr *gatewayclient.Error
		if err := call(); !errors.As(err, &gatewayErr) || gatewayErr.Code != "gateway_capability_unsupported" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	data, rv, _ := fake.Get(ctx)
	if rv != "1" || string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-1" || store.Load().Generation != 1 || store.Load().UpstreamAPIKey != "test-upstream-key-1" {
		t.Fatalf("responses 槽被改写: rv=%s generation=%d", rv, store.Load().Generation)
	}
}
