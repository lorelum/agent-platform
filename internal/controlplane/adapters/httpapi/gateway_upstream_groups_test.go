package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// 预置组自助管理端点（#156）：CP 只做三件事——转发值到网关、把引用面（profile）
// 的守卫/重绑管起来、把组列表补上 baseURL 与指纹。凭据明文不出接口、不进日志。

func newGroupServer(t *testing.T) (*Server, *fakeGatewayClient, *sqlite.Store) {
	t.Helper()
	cfg := &config.Config{
		ListenAddr: ":0",
		DBPath:     filepath.Join(t.TempDir(), "test.db"),
		LogLevel:   "info",
		APIToken:   "test-token",
	}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	fake := &fakeGatewayClient{}
	s := newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), fake, nil)
	return s, fake, store
}

func TestCreateGatewayUpstreamGroupDoesNotExposeKey(t *testing.T) {
	s, _, _ := newGroupServer(t)

	rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay", "test-token", `{"baseURL":"http://upstream.example:3000","apiKey":"sk-new"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d body=%s", rec.Code, rec.Body.String())
	}
	// 响应不含 key 明文，只有指纹。
	if strings.Contains(rec.Body.String(), "sk-new") {
		t.Fatalf("响应泄露 key 明文: %s", rec.Body.String())
	}
	var view struct {
		Alias          string `json:"alias"`
		BaseURL        string `json:"baseURL"`
		KeyFingerprint string `json:"keyFingerprint"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Alias != "relay" || view.KeyFingerprint == "" {
		t.Fatalf("视图 = %+v", view)
	}

	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/RELAY", "test-token", `{"baseURL":"http://upstream.example:3000","apiKey":"sk-new"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法别名 = %d", rec.Code)
	}
	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay", "test-token", `{"baseURL":"http://upstream.example:3000"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 apiKey = %d", rec.Code)
	}
}

func TestCreateGatewayUpstreamGroupMapsNameConflict(t *testing.T) {
	s, fake, _ := newGroupServer(t)
	// #156 验收反馈：网关报文点名了冲突组，CP 必须原样带上——只给通用文案时
	// 界面（以及调用方）看不出跟哪一组撞了。
	fake.groupErr = &gatewayclient.Error{
		Operation: "/admin/upstreams/{alias}", Status: http.StatusConflict,
		Detail: `upstream group "relay" already exists`,
		Err:    errors.New("conflict"),
	}
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay", "test-token", `{"baseURL":"http://upstream.example:3000","apiKey":"sk-new"}`)
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("网关 409 映射 = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(decodeError(t, rec).Error.Message, "relay") {
		t.Fatalf("409 应带上网关点名的冲突组: %s", rec.Body.String())
	}
}

func TestDeleteGatewayUpstreamGroupGuardsProfileReferences(t *testing.T) {
	s, fake, store := newGroupServer(t)
	ctx := context.Background()
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{
		ID: "prof-1", Framework: "codex", Name: "relay-pro", DataJSON: `{}`, UpstreamAlias: "relay",
	}); err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, s.Handler(), "DELETE", "/v1/gateway/upstreams/relay", "test-token")
	if rec.Code != http.StatusConflict {
		t.Fatalf("有引用应 409, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "prof-1") {
		t.Fatalf("409 应点名 profile: %s", rec.Body.String())
	}
	if fake.deleteHit {
		t.Fatal("守卫命中时不应转发删除")
	}

	// 先重绑再删：引用消失 → 转发删除
	profile, err := store.GetCatalogProfile(ctx, "prof-1")
	if err != nil {
		t.Fatal(err)
	}
	profile.UpstreamAlias = "other"
	if err := store.UpdateCatalogProfile(ctx, "prof-1", &profile); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), "DELETE", "/v1/gateway/upstreams/relay", "test-token")
	if rec.Code != http.StatusOK || !fake.deleteHit {
		t.Fatalf("无引用应转发删除, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"existed":true`) {
		t.Fatalf("删除响应 = %s", rec.Body.String())
	}
}

func TestRenameGatewayUpstreamRebindsProfiles(t *testing.T) {
	s, fake, store := newGroupServer(t)
	ctx := context.Background()
	for _, id := range []string{"prof-a", "prof-b"} {
		if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{
			ID: id, Framework: "codex", Name: id, DataJSON: `{}`, UpstreamAlias: "relay",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{
		ID: "prof-c", Framework: "codex", Name: "prof-c", DataJSON: `{}`, UpstreamAlias: "untouched",
	}); err != nil {
		t.Fatal(err)
	}

	rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay/rename", "test-token", `{"newAlias":"relay-pro"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d body=%s", rec.Code, rec.Body.String())
	}
	if fake.gotAlias != "relay" || fake.gotRename != "relay-pro" {
		t.Fatalf("转发 rename = %q -> %q", fake.gotAlias, fake.gotRename)
	}
	var body struct {
		Group struct {
			Alias string `json:"alias"`
		} `json:"group"`
		Rebound []string            `json:"rebound"`
		Failed  []map[string]string `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Group.Alias != "relay-pro" || len(body.Rebound) != 2 || len(body.Failed) != 0 {
		t.Fatalf("rename 结果 = %+v", body)
	}
	for _, id := range []string{"prof-a", "prof-b"} {
		p, err := store.GetCatalogProfile(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if p.UpstreamAlias != "relay-pro" {
			t.Fatalf("%s 未重绑: %q", id, p.UpstreamAlias)
		}
	}
	untouched, err := store.GetCatalogProfile(ctx, "prof-c")
	if err != nil {
		t.Fatal(err)
	}
	if untouched.UpstreamAlias != "untouched" {
		t.Fatalf("无关 profile 被改动: %q", untouched.UpstreamAlias)
	}

	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay/rename", "test-token", `{"newAlias":"relay"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("同名改名 = %d", rec.Code)
	}
}

func TestGatewayUpstreamGroupRoutesRequireAuthAndRejectMethods(t *testing.T) {
	s, _, _ := newGroupServer(t)
	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/relay", "wrong-token", `{"baseURL":"http://upstream.example:3000","apiKey":"sk"} `); rec.Code != http.StatusUnauthorized {
		t.Fatalf("鉴权 = %d", rec.Code)
	}
	if rec := doReq(t, s.Handler(), "PUT", "/v1/gateway/upstreams/relay", "test-token"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("错误方法 = %d", rec.Code)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams/relay/rename", "test-token"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("rename 错误方法 = %d", rec.Code)
	}
}
