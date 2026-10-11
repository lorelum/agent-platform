package gateway

import (
	"net/http/httptest"
	"testing"
)

// 组端点（#156）的管理面语义：PUT 建/替换 + 唯一性 409；DELETE 幂等；rename
// 原子改键名 + 目标占用 409 / 源缺失 404；白名单外的（方法, 路径）仍是 404。
// 组操作全程不触碰生效槽（generation 不变）。

// newAdminServerForStore 用调用方建好的 Store 起管理面（需要读同一实例的 generation）。
func newAdminServerForStore(t *testing.T, store *Store) *httptest.Server {
	t.Helper()
	admin := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(ExecAuthOptions{})})
	srv := httptest.NewServer(admin.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestAdminUpstreamGroupPutAndConflict(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	srv := newAdminServerForStore(t, store)
	generation := store.Load().Generation

	status, body := adminDo(t, srv, "PUT", "/admin/upstreams/relay",
		`{"baseURL":"http://upstream.example:3020","apiKey":"relay-key-1"}`, true)
	if status != 200 {
		t.Fatalf("PUT 状态码 = %d body=%v", status, body)
	}
	if body["alias"] != "relay" || body["baseURL"] != "http://upstream.example:3020" {
		t.Fatalf("PUT 响应 = %v", body)
	}
	if fp, _ := body["keyFingerprint"].(string); fp != KeyFingerprint("relay-key-1") {
		t.Fatalf("指纹 = %v", body["keyFingerprint"])
	}
	if raw := string(fake.fields[PresetAPIKeyKey("relay")]); raw != "relay-key-1" {
		t.Fatalf("Secret 未写入: %q", raw)
	}
	if got := store.Load().Generation; got != generation {
		t.Fatalf("建组不应触碰生效槽: %d -> %d", generation, got)
	}

	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/relay2",
		`{"baseURL":"http://upstream.example:3020","apiKey":"relay-key-1"}`, true); status != 409 {
		t.Fatalf("同值两组状态码 = %d, 期望 409", status)
	}
	if status, body := adminDo(t, srv, "PUT", "/admin/upstreams/relay",
		`{"baseURL":"ftp://upstream.example","apiKey":"relay-key-1"}`, true); status != 400 {
		t.Fatalf("非法 origin 状态码 = %d body=%v", status, body)
	}
	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/relay",
		`{"baseURL":"http://upstream.example:3020"}`, true); status != 400 {
		t.Fatalf("缺 apiKey 状态码 = %d, 期望 400", status)
	}
	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/relay",
		`{"baseURL":"http://upstream.example:3020","apiKey":"k","extra":1}`, true); status != 400 {
		t.Fatalf("未知字段状态码 = %d, 期望 400", status)
	}
	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/RELAY",
		`{"baseURL":"http://upstream.example:3020","apiKey":"k"}`, true); status != 400 {
		t.Fatalf("非法别名状态码 = %d, 期望 400", status)
	}
	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/relay",
		`{"baseURL":"http://upstream.example:3020","apiKey":"k"}`, false); status != 401 {
		t.Fatalf("未鉴权状态码 = %d, 期望 401", status)
	}
}

func TestAdminUpstreamGroupDeleteAndRename(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	generation := store.Load().Generation
	srv := newAdminServerForStore(t, store)

	status, body := adminDo(t, srv, "POST", "/admin/upstreams/corp/rename", `{"newAlias":"corp-pro"}`, true)
	if status != 200 {
		t.Fatalf("rename 状态码 = %d body=%v", status, body)
	}
	if body["alias"] != "corp-pro" {
		t.Fatalf("rename 响应 = %v", body)
	}
	if _, ok := fake.fields[PresetAPIKeyKey("corp")]; ok {
		t.Fatal("旧键未删除")
	}
	if got := string(fake.fields[PresetAPIKeyKey("corp-pro")]); got != "test-preset-key-corp" {
		t.Fatalf("改名后取值 = %q", got)
	}
	if got := store.Load().Generation; got != generation {
		t.Fatalf("rename 不应触碰生效槽: %d -> %d", generation, got)
	}

	if status, _ := adminDo(t, srv, "POST", "/admin/upstreams/nope/rename", `{"newAlias":"x"}`, true); status != 404 {
		t.Fatalf("源缺失状态码 = %d, 期望 404", status)
	}
	if status, _ := adminDo(t, srv, "POST", "/admin/upstreams/corp-pro/rename", `{"newAlias":"corp-pro"}`, true); status != 400 {
		t.Fatalf("同名改名状态码 = %d, 期望 400", status)
	}
	if status, _ := adminDo(t, srv, "POST", "/admin/upstreams/corp-pro/rename", `{}`, true); status != 400 {
		t.Fatalf("缺 newAlias 状态码 = %d, 期望 400", status)
	}

	status, body = adminDo(t, srv, "DELETE", "/admin/upstreams/corp-pro", "", true)
	if status != 200 || body["existed"] != true {
		t.Fatalf("DELETE 状态码 = %d body=%v", status, body)
	}
	status, body = adminDo(t, srv, "DELETE", "/admin/upstreams/corp-pro", "", true)
	if status != 200 || body["existed"] != false {
		t.Fatalf("重复 DELETE 应幂等: %d %v", status, body)
	}

	// 白名单外的方法组合仍是 404（与既有分发语义一致）
	if status, _ := adminDo(t, srv, "PATCH", "/admin/upstreams/corp-pro", "", true); status != 404 {
		t.Fatalf("PATCH 状态码 = %d, 期望 404", status)
	}
	if status, _ := adminDo(t, srv, "GET", "/admin/upstreams/corp-pro", "", true); status != 404 {
		t.Fatalf("GET 单组状态码 = %d, 期望 404", status)
	}
}

func TestAdminUpstreamGroupPathShapeRejectsTraversal(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	srv := newAdminServer(t, fake, nil)
	// 后缀式路由沿用既有语义：形状不合规的别名进 handler 拿 400，而不是 404
	if status, body := adminDo(t, srv, "POST", "/admin/upstreams/a%2F..%2Fb/rename", `{"newAlias":"x"}`, true); status != 400 {
		t.Fatalf("穿越形状状态码 = %d body=%v, 期望 400", status, body)
	}
	// 多段路径不落 PUT/DELETE → 404
	if status, _ := adminDo(t, srv, "PUT", "/admin/upstreams/a/b", `{"baseURL":"http://x:3000","apiKey":"k"}`, true); status != 404 {
		t.Fatalf("多段 PUT 状态码 = %d, 期望 404", status)
	}
}
