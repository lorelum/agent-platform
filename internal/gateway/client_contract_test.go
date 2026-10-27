package gateway

import (
	"context"
	"errors"
	"net/http"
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
	client, err := gatewayclient.NewHTTPClient(srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	ctx := context.Background()
	if _, err := client.CreateUpstreamGroup(ctx, "relay-a", "https://relay.example.com", "relay-key-a"); err != nil {
		t.Fatalf("建 relay-a: %v", err)
	}
	// Creating the same alias must report a conflict without replacing its credential.
	_, err = client.CreateUpstreamGroup(ctx, "relay-a", "https://other.example.com", "replacement-key")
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

func TestPresetCreateEditAndAmbiguousMatch(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	srv := newAdminServer(t, fake, nil)
	client, err := gatewayclient.NewHTTPClient(srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := client.CreateUpstreamGroup(ctx, "a", "https://relay.example.com", "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateUpstreamGroup(ctx, "b", first.BaseURL, "fixture-key")
	if err != nil || first.KeyFingerprint != second.KeyFingerprint {
		t.Fatalf("duplicate credentials rejected: %v", err)
	}
	if _, err := client.ActivateUpstream(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	groups, err := client.ListUpstreams(ctx)
	if err != nil || groups.ActiveAlias != nil {
		t.Fatalf("multiple matching groups must not select one: %+v %v", groups, err)
	}
	updated, err := client.UpdateUpstreamGroup(ctx, "a", gatewayclient.UpstreamGroupUpdate{BaseURL: ptr("https://other.example.com")})
	if err != nil || updated.BaseURL != "https://other.example.com" || updated.KeyFingerprint != first.KeyFingerprint {
		t.Fatalf("address-only update did not preserve credential: %+v %v", updated, err)
	}
	groups, err = client.ListUpstreams(ctx)
	if err != nil || groups.ActiveAlias == nil || *groups.ActiveAlias != "b" {
		t.Fatalf("remaining unique match was not identified: %+v %v", groups, err)
	}
	for _, tc := range []struct {
		alias  string
		update gatewayclient.UpstreamGroupUpdate
		status int
	}{
		{"a", gatewayclient.UpstreamGroupUpdate{APIKey: ptr("")}, http.StatusBadRequest},
		{"missing", gatewayclient.UpstreamGroupUpdate{APIKey: ptr("replacement-key")}, http.StatusNotFound},
	} {
		_, err := client.UpdateUpstreamGroup(ctx, tc.alias, tc.update)
		var remote *gatewayclient.Error
		if !errors.As(err, &remote) || remote.Status != tc.status {
			t.Fatalf("update %s = %v, want %d", tc.alias, err, tc.status)
		}
	}
	if string(secretFields(t, fake)[PresetAPIKeyKey("a")]) != "fixture-key" {
		t.Fatal("rejected empty credential changed the stored key")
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
	client, err := gatewayclient.NewHTTPClient(srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.GetConfig(context.Background())
	if err != nil || view.UpstreamBaseURL != "http://upstream.infra-prod.svc:3000" || *view.APIKey.Fingerprint != KeyFingerprint("test-upstream-key-1") {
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
