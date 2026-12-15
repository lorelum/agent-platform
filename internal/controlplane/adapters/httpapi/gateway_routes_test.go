package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
)

type protocolFakeGatewayClient struct {
	fakeGatewayClient
	configs   map[string]gatewayclient.ConfigView
	upstreams map[string]gatewayclient.UpstreamsView
	cfgErrs   map[string]error
	upErrs    map[string]error
}

func (f *protocolFakeGatewayClient) GetProtocolConfig(_ context.Context, protocol string) (gatewayclient.ConfigView, error) {
	if err := f.cfgErrs[protocol]; err != nil {
		return gatewayclient.ConfigView{}, err
	}
	return f.configs[protocol], nil
}

func (f *protocolFakeGatewayClient) ListProtocolUpstreams(_ context.Context, protocol string) (gatewayclient.UpstreamsView, error) {
	if err := f.upErrs[protocol]; err != nil {
		return gatewayclient.UpstreamsView{}, err
	}
	return f.upstreams[protocol], nil
}

func TestGatewayOverviewEndpoint(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	member := createSessionFixtureUser(t, s, ctx, "gw-member")
	memberCookie := authenticatedFixtureCookie(t, s, member)

	// 1. Gateway unavailable -> 503.
	s.gateway = nil
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/gateway/overview", "test-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable gateway = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Non-admin -> 403.
	if rec := serveSession(s, http.MethodGet, "/v1/gateway/overview", memberCookie, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin gateway overview = %d %s", rec.Code, rec.Body.String())
	}

	// 3. 200 with 3 protocols + single deduplicated groups.
	respAlias := "relay-a"
	chatAlias := "relay-b"
	groups := []gatewayclient.UpstreamGroupView{
		{Alias: "relay-a", BaseURL: "https://a.example", KeyFingerprint: "sha256:11111111…aaaa"},
		{Alias: "relay-b", BaseURL: "https://b.example", KeyFingerprint: "sha256:22222222…bbbb"},
	}
	fake := &protocolFakeGatewayClient{
		configs: map[string]gatewayclient.ConfigView{
			"responses": {UpstreamBaseURL: "https://a.example", Generation: 7},
			"chat":      {UpstreamBaseURL: "https://b.example", Generation: 7},
			"messages":  {UpstreamBaseURL: "", Generation: 7},
		},
		upstreams: map[string]gatewayclient.UpstreamsView{
			"responses": {Groups: groups, ActiveAlias: &respAlias},
			"chat":      {Groups: groups, ActiveAlias: &chatAlias},
			"messages":  {Groups: groups, ActiveAlias: nil},
		},
	}
	s.gateway = fake

	rec := doReq(t, s.Handler(), http.MethodGet, "/v1/gateway/overview", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("gateway overview = %d %s", rec.Code, rec.Body.String())
	}
	var got GatewayOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Groups) != 2 || got.Groups[0].Alias != "relay-a" || got.Groups[1].Alias != "relay-b" {
		t.Fatalf("groups = %+v", got.Groups)
	}
	if len(got.Protocols) != 3 {
		t.Fatalf("protocols len = %d", len(got.Protocols))
	}
	if got.Protocols["responses"].Config.UpstreamBaseURL != "https://a.example" || got.Protocols["responses"].ActiveAlias == nil || *got.Protocols["responses"].ActiveAlias != "relay-a" {
		t.Fatalf("responses = %+v", got.Protocols["responses"])
	}
	if got.Protocols["chat"].Config.UpstreamBaseURL != "https://b.example" || got.Protocols["chat"].ActiveAlias == nil || *got.Protocols["chat"].ActiveAlias != "relay-b" {
		t.Fatalf("chat = %+v", got.Protocols["chat"])
	}
	if got.Protocols["messages"].Config.UpstreamBaseURL != "" || got.Protocols["messages"].ActiveAlias != nil {
		t.Fatalf("messages = %+v", got.Protocols["messages"])
	}

	// 4. Empty groups serializes as [] (never null).
	fake.upstreams["responses"] = gatewayclient.UpstreamsView{Groups: nil, ActiveAlias: nil}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/gateway/overview", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"groups":[]`) {
		t.Fatalf("empty groups = %d %s", rec.Code, rec.Body.String())
	}

	// 5. Partial failure propagates mapped gateway error.
	fake.upErrs = map[string]error{
		"messages": &gatewayclient.Error{Operation: "/admin/protocols/messages/upstreams", Status: http.StatusServiceUnavailable, Code: "upstream_not_configured"},
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/gateway/overview", "test-token")
	if rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "UPSTREAM_NOT_CONFIGURED" {
		t.Fatalf("partial failure = %d %s", rec.Code, rec.Body.String())
	}
}
