package httpapi

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestGatewayUpstreamsRoute 预置组列表（#146 / #156）：每组回别名 + baseURL +
// key 指纹与 active 标记；未装配 503；读取失败按映射错误返回。
func TestGatewayUpstreamsRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配=%d body=%s", rec.Code, rec.Body.String())
	}

	s.gateway = &fakeGatewayClient{
		groups: []gatewayclient.UpstreamGroupView{
			{Alias: "azure", BaseURL: "https://azure.example", KeyFingerprint: "sha256:aaaaaaaa…aaaa"},
			{Alias: "corp", BaseURL: "https://relay.example", KeyFingerprint: "sha256:cccccccc…cccc"},
		},
		activeAlias: "azure",
	}
	rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("upstreams=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Groups      []gatewayclient.UpstreamGroupView `json:"groups"`
		ActiveAlias *string                           `json:"activeAlias"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Groups) != 2 || body.ActiveAlias == nil || *body.ActiveAlias != "azure" {
		t.Fatalf("upstreams body=%s", rec.Body.String())
	}
	if body.Groups[1].Alias != "corp" || body.Groups[1].BaseURL != "https://relay.example" ||
		body.Groups[1].KeyFingerprint != "sha256:cccccccc…cccc" {
		t.Fatalf("组视图缺字段: %+v", body.Groups[1])
	}
	// 无匹配组（手工切换后）：activeAlias 为 null，groups 仍为数组（不是 null）
	s.gateway = &fakeGatewayClient{groups: nil}
	rec = doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"groups":[]`) || !strings.Contains(rec.Body.String(), `"activeAlias":null`) {
		t.Fatalf("空列表形状错: %s", rec.Body.String())
	}

	s.gateway = &fakeGatewayClient{aliasErr: &gatewayclient.Error{Status: 503, Code: "upstream_not_configured"}}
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
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "c-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "c-creating", Name: "c", Framework: "codex", Status: "creating", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-1", Framework: "codex", Name: "direct", DataJSON: `{"entries":[{"displayName":"GPT-5.6","model":"gpt-5.6-luna","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}`}); err != nil {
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

	// 未装配 agentconfig application（纯 API 形态）→ 503
	bare := newTestServer(t, "test-token")
	if err := createHTTPFixtureContainer(fixtureStore(bare), context.Background(), &environment.Container{ID: "c-run", Name: "running", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	rec = doBodyReq(t, bare.Handler(), "POST", "/v1/containers/c-run/catalog-profile", "test-token", `{"profileId":"prof-1"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("agentconfig 未装配=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetCatalogActivationRoute(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "c-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}

	// none：容器存在但从未激活
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"none"`) {
		t.Fatalf("none=%d body=%s", rec.Code, rec.Body.String())
	}

	put := func(id, action, detail string) {
		t.Helper()
		if err := store.AppendAuditLog(ctx, &audit.AuditLog{ID: id, Who: "admin", Action: action, Target: "container:c-run", DetailJSON: detail}); err != nil {
			t.Fatal(err)
		}
	}
	// activating（最新 = accepted）
	put("b1", "container.catalog.accepted", `{"profile":"prof-1"}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activating"`) || !strings.Contains(rec.Body.String(), `"profileId":"prof-1"`) {
		t.Fatalf("activating=%d body=%s", rec.Code, rec.Body.String())
	}
	// Historical restart evidence must not become native reload success.
	put("b2", "container.catalog.activated", `{"profile":"prof-1","restarted":true}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if !strings.Contains(rec.Body.String(), `"status":"unknown"`) {
		t.Fatalf("historical result=%s", rec.Body.String())
	}
	put("b2a", "container.catalog.activated", `{"profile":"prof-1","result":{"catalogSHA256":"h","file":{"status":"succeeded"},"discovery":{"status":"succeeded"},"directories":[{"cwd":"/workspace","status":"succeeded"}],"sessions":[{"agentId":"a","cwd":"/workspace","status":"failed"}]}}`)
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile", "test-token")
	if !strings.Contains(rec.Body.String(), `"status":"partial"`) {
		t.Fatalf("partial result must not become success: %s", rec.Body.String())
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

func TestCatalogOperationIDIsStrict(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "c-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	put := func(id, action, detail string) {
		t.Helper()
		if err := store.AppendAuditLog(ctx, &audit.AuditLog{ID: id, Who: "admin", Action: action, Target: "container:c-run", DetailJSON: detail}); err != nil {
			t.Fatal(err)
		}
	}
	put("op-a", "container.catalog.accepted", `{"profile":"prof-a","operationId":"op-a"}`)
	put("op-b", "container.catalog.accepted", `{"profile":"prof-b","operationId":"op-b"}`)
	put("op-b-done", "container.catalog.activated", `{"profile":"prof-b","operationId":"op-b","result":{"catalogSHA256":"h","file":{"status":"succeeded"},"discovery":{"status":"succeeded"},"directories":[{"cwd":"/workspace","status":"succeeded"}],"sessions":[]}}`)

	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile?operationId=op-a", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activating"`) || !strings.Contains(rec.Body.String(), "prof-a") || strings.Contains(rec.Body.String(), "prof-b") {
		t.Fatalf("op-a must not borrow op-b: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile?operationId=op-b", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activated"`) || !strings.Contains(rec.Body.String(), `"operationId":"op-b"`) {
		t.Fatalf("op-b=%d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-run/catalog-profile?operationId=missing", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown operation=%d %s", rec.Code, rec.Body.String())
	}
}

// protocol 查询参数（#266）：CP 缺省 responses，显式值经真实 gatewayclient 原样到达网关；
// 重复或空值在边界拒绝，网关零触达。
func TestUpstreamModelsProtocolForwarding(t *testing.T) {
	var (
		mu      sync.Mutex
		queries []string
	)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer gw-admin" {
			t.Errorf("admin token not sent to gateway")
		}
		_, _ = io.WriteString(w, `{"models":[{"id":"m"}]}`)
	}))
	defer gw.Close()
	calls := func() int { mu.Lock(); defer mu.Unlock(); return len(queries) }
	last := func() string { mu.Lock(); defer mu.Unlock(); return queries[len(queries)-1] }
	client, err := gatewayclient.NewHTTPClient(gw.URL, "gw-admin", gw.Client())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, "test-token")
	s.gateway = client
	for _, tc := range []struct {
		path, wantQuery string
		status          int
		code            string
	}{
		{"/v1/catalog/upstream-models", "protocol=responses", http.StatusOK, ""},
		{"/v1/catalog/upstream-models?protocol=messages", "protocol=messages", http.StatusOK, ""},
		{"/v1/catalog/upstream-models?alias=corp&protocol=chat", "alias=corp&protocol=chat", http.StatusOK, ""},
		{"/v1/catalog/upstream-models?alias=Corp", "", http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"/v1/catalog/upstream-models?protocol=", "", http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"/v1/catalog/upstream-models?protocol=bogus", "", http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"/v1/catalog/upstream-models?protocol=chat&protocol=messages", "", http.StatusBadRequest, "INVALID_ARGUMENT"},
	} {
		before := calls()
		rec := doReq(t, s.Handler(), "GET", tc.path, "test-token")
		if rec.Code != tc.status || (tc.code != "" && decodeError(t, rec).Error.Code != tc.code) {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if tc.wantQuery == "" {
			if calls() != before {
				t.Fatalf("%s reached gateway", tc.path)
			}
			continue
		}
		if calls() != before+1 || last() != tc.wantQuery {
			t.Fatalf("%s: gateway calls=%d query=%q", tc.path, calls()-before, last())
		}
	}
}

func TestUpstreamModelsInvalidProtocolBeforeGatewayDependency(t *testing.T) {
	s := newTestServer(t, "test-token")
	s.gateway = nil
	for _, query := range []string{"protocol=", "protocol=unknown"} {
		rec := doReq(t, s.Handler(), "GET", "/v1/catalog/upstream-models?"+query, "test-token")
		if rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
			t.Fatalf("%s: invalid protocol returned dependency failure: %d %s", query, rec.Code, rec.Body.String())
		}
	}
}

// Keep the existing distinction: bad CRUD input is CONFIG_INVALID, while an
// invalid stored profile propagated by resident retains its INTERNAL mapping.
func TestNativeCatalogErrorsKeepHTTPContract(t *testing.T) {
	s, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	invalid := `{"entries":[{"displayName":"x","model":"m","contextWindow":0,"reasoningLevels":["low"]}]}`
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"prof-invalid","framework":"codex","name":"invalid","data":`+invalid+`}`)
	if rec.Code != http.StatusUnprocessableEntity || decodeError(t, rec).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("CRUD validation: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-invalid", Framework: "codex", Name: "invalid", DataJSON: invalid}); err != nil {
		t.Fatal(err)
	}
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "c-invalid", Name: "invalid", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/containers/c-invalid/catalog-profile", `{"profileId":"prof-invalid"}`},
		{"/v1/containers", `{"name":"invalid-create","framework":"codex","agents":["codex"],"githubConfigId":"github-000000000001","larkConfigId":"lark-000000000001","resources":{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}},"catalogProfileId":"prof-invalid"}`},
	} {
		rec := doBodyReq(t, s.Handler(), "POST", tc.path, "test-token", tc.body)
		if rec.Code != http.StatusInternalServerError || decodeError(t, rec).Error.Code != "INTERNAL" {
			t.Fatalf("stored native spec (%s): %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}
