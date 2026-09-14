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
	models []k8s.UpstreamModel
	err    error
}

func (f fakeUpstreamFetcher) FetchUpstreamModels(context.Context) ([]k8s.UpstreamModel, error) {
	return f.models, f.err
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

	s.SetUpstreamFetcher(fakeUpstreamFetcher{models: []k8s.UpstreamModel{{ID: "gpt-5.6-luna"}, {ID: "glm-5"}}})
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
		s.SetUpstreamFetcher(fakeUpstreamFetcher{err: tc.err})
		rec := doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models", "test-token")
		if rec.Code != tc.code || decodeError(t, rec).Error.Code != tc.want {
			t.Fatalf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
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
