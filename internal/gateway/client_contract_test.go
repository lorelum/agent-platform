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
