package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

type fakeUpstreamFetcher struct {
	models      []k8s.UpstreamModel
	err         error
	groups      []k8s.UpstreamGroup
	activeAlias string
	aliasErr    error
	gotAlias    string
}

func (f *fakeUpstreamFetcher) FetchUpstreamModels(_ context.Context, alias string) ([]k8s.UpstreamModel, error) {
	f.gotAlias = alias
	return f.models, f.err
}

func (f *fakeUpstreamFetcher) ListUpstreamGroups(context.Context) ([]k8s.UpstreamGroup, string, error) {
	return f.groups, f.activeAlias, f.aliasErr
}

// TestUpstreamModelsRoute 上游名单端点：200 名单投影 / 各错误分类可区分 /
// 未装配 503。
func TestUpstreamModelsRoute(t *testing.T) {
	s := newTestServer(t, "test-token")

	// 未装配（stdio 形态）→ 503
	rec := doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models", "test-token")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配 upstream=%d body=%s", rec.Code, rec.Body.String())
	}

	fetcher := &fakeUpstreamFetcher{models: []k8s.UpstreamModel{{ID: "gpt-5.6-luna"}, {ID: "glm-5"}}}
	s.SetUpstreamFetcher(fetcher)
	rec = doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("upstream=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Models []k8s.UpstreamModel `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Models) != 2 || body.Models[0].ID != "gpt-5.6-luna" {
		t.Fatalf("upstream body=%s err=%v", rec.Body.String(), err)
	}

	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"凭据未配置", k8s.ErrUpstreamConfigMissing, http.StatusServiceUnavailable, "UPSTREAM_NOT_CONFIGURED"},
		{"凭据被拒", k8s.ErrUpstreamAuth, http.StatusBadGateway, "UPSTREAM_AUTH_FAILED"},
		{"端点不支持", k8s.ErrUpstreamUnsupported, http.StatusBadGateway, "UPSTREAM_ENDPOINT_UNSUPPORTED"},
		{"超时", k8s.ErrUpstreamTimeout, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT"},
		{"不可达", k8s.ErrUpstreamUnreachable, http.StatusBadGateway, "UPSTREAM_UNREACHABLE"},
	} {
		s.SetUpstreamFetcher(&fakeUpstreamFetcher{err: tc.err})
		rec := doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models", "test-token")
		if rec.Code != tc.code || decodeError(t, rec).Error.Code != tc.want {
			t.Fatalf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

// TestUpstreamModelsAliasRoute alias 参数（#146）：透传到取数器；未定义 404；
// 形状非法 400（不落到取数器）。
func TestUpstreamModelsAliasRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	fetcher := &fakeUpstreamFetcher{models: []k8s.UpstreamModel{{ID: "deepseek-v4"}}}
	s.SetUpstreamFetcher(fetcher)

	rec := doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models?alias=corp", "test-token")
	if rec.Code != http.StatusOK || fetcher.gotAlias != "corp" {
		t.Fatalf("alias 未透传: code=%d gotAlias=%q body=%s", rec.Code, fetcher.gotAlias, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models", "test-token")
	if rec.Code != http.StatusOK || fetcher.gotAlias != "" {
		t.Fatalf("缺省应回落当前上游: code=%d gotAlias=%q", rec.Code, fetcher.gotAlias)
	}

	fetcher.err = k8s.ErrUpstreamAliasNotFound
	rec = doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models?alias=nope", "test-token")
	if rec.Code != http.StatusNotFound || decodeError(t, rec).Error.Code != "UPSTREAM_ALIAS_NOT_FOUND" {
		t.Fatalf("alias 未配置: code=%d body=%s", rec.Code, rec.Body.String())
	}

	fetcher.err = nil
	rec = doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models?alias=Corp", "test-token")
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("非法 alias 形状: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestGatewayUpstreamsRoute 预置组列表（#146 / #156）：每组回别名 + baseURL +
// key 指纹与 active 标记；未装配 503；读取失败按映射错误返回。
func TestGatewayUpstreamsRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配=%d body=%s", rec.Code, rec.Body.String())
	}

	s.SetUpstreamFetcher(&fakeUpstreamFetcher{
		groups: []k8s.UpstreamGroup{
			{Alias: "azure", BaseURL: "https://azure.example", KeyFingerprint: k8s.KeyFingerprint("sk-azure")},
			{Alias: "corp", BaseURL: "https://relay.example", KeyFingerprint: k8s.KeyFingerprint("sk-corp")},
		},
		activeAlias: "azure",
	})
	rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("upstreams=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Groups      []k8s.UpstreamGroup `json:"groups"`
		ActiveAlias *string             `json:"activeAlias"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Groups) != 2 || body.ActiveAlias == nil || *body.ActiveAlias != "azure" {
		t.Fatalf("upstreams body=%s", rec.Body.String())
	}
	if body.Groups[1].Alias != "corp" || body.Groups[1].BaseURL != "https://relay.example" ||
		body.Groups[1].KeyFingerprint != k8s.KeyFingerprint("sk-corp") {
		t.Fatalf("组视图缺字段: %+v", body.Groups[1])
	}
	// 无匹配组（手工切换后）：activeAlias 为 null，groups 仍为数组（不是 null）
	s.SetUpstreamFetcher(&fakeUpstreamFetcher{groups: nil})
	rec = doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"groups":[]`) || !strings.Contains(rec.Body.String(), `"activeAlias":null`) {
		t.Fatalf("空列表形状错: %s", rec.Body.String())
	}

	s.SetUpstreamFetcher(&fakeUpstreamFetcher{aliasErr: k8s.ErrUpstreamConfigMissing})
	rec = doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("读取失败=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestActivateCatalogProfileRoute 激活端点（异步 202 语义）：受理校验错误
// 同步映射（404/409/422），受理成功立即 202 不等链体。
func TestActivateCatalogProfileRoute(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "c-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateContainer(ctx, &storage.Container{ID: "c-creating", Name: "c", Framework: "codex", Status: "creating", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-1", Framework: "codex", Name: "direct", DataJSON: `{"entries":[{"displayName":"GPT-5.6","model":"gpt-5.6-luna","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}`}); err != nil {
		t.Fatal(err)
	}

	// 受理成功：立即 202（不等后台链）
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c-run/catalog-profile", "test-token", `{"profileId":"prof-1"}`)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"status":"accepted"`) {
		t.Fatalf("activate=%d body=%s", rec.Code, rec.Body.String())
	}

	// 受理校验错误同步映射
	for _, tc := range []struct {
		name, path, body string
		code             int
		want             string
	}{
		{"容器不存在", "/v1/containers/c-none/catalog-profile", `{"profileId":"prof-1"}`, http.StatusNotFound, "NOT_FOUND"},
		{"非 running", "/v1/containers/c-creating/catalog-profile", `{"profileId":"prof-1"}`, http.StatusConflict, "CONFLICT"},
		{"profile 不存在", "/v1/containers/c-run/catalog-profile", `{"profileId":"prof-x"}`, http.StatusNotFound, "NOT_FOUND"},
		{"缺 profileId", "/v1/containers/c-run/catalog-profile", `{}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
	} {
		rec := doBodyReq(t, s.Handler(), "POST", tc.path, "test-token", tc.body)
		if rec.Code != tc.code || decodeError(t, rec).Error.Code != tc.want {
			t.Fatalf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 未装配 creator（纯 API 形态）→ 503
	bare := newTestServer(t, "test-token")
	rec = doBodyReq(t, bare.Handler(), "POST", "/v1/containers/c-run/catalog-profile", "test-token", `{"profileId":"prof-1"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("creator 未装配=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestGetCatalogActivationRoute（#174）：生效状态回读——none → activating →
// activated（mode/restarted）→ failed（failedReason）；容器不存在 404。
func TestGetCatalogActivationRoute(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "c-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}

	// none：容器存在但从未激活
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"none"`) {
		t.Fatalf("none=%d body=%s", rec.Code, rec.Body.String())
	}

	put := func(id, action, detail string) {
		t.Helper()
		if err := store.AppendAuditLog(ctx, &storage.AuditLog{ID: id, Who: "admin", Action: action, Target: "container:c-run", DetailJSON: detail}); err != nil {
			t.Fatal(err)
		}
	}
	// activating（最新 = accepted）
	put("b1", "container.catalog.accepted", `{"profile":"prof-1"}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activating"`) || !strings.Contains(rec.Body.String(), `"profileId":"prof-1"`) {
		t.Fatalf("activating=%d body=%s", rec.Code, rec.Body.String())
	}
	// activated：pod 内热载终态（mode/restarted 透出）
	put("b2", "container.catalog.activated", `{"profile":"prof-1","mode":"in-pod","restarted":true}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activated"`) ||
		!strings.Contains(rec.Body.String(), `"mode":"in-pod"`) || !strings.Contains(rec.Body.String(), `"restarted":true`) {
		t.Fatalf("activated=%d body=%s", rec.Code, rec.Body.String())
	}
	// failed 终态（最新事件定状态）
	put("b3", "container.catalog.failed", `{"profile":"prof-2","err":"boom"}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"failed"`) || !strings.Contains(rec.Body.String(), `"failedReason":"boom"`) {
		t.Fatalf("failed=%d body=%s", rec.Code, rec.Body.String())
	}

	// 容器不存在 → 404（存在性校验先于审计回读）
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-none/catalog-profile", "test-token")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("404=%d body=%s", rec.Code, rec.Body.String())
	}
}
