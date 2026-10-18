package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
)

// ADR 0021 §1/§4：chat / messages 两个可缺省槽与 responses 共用一个快照与 generation。

func TestProtocolSlotsOptionalAndFailClosed(t *testing.T) {
	// 只有现有键（零迁移）：新槽未配置，按协议 GET 返回未配置状态。
	srv := newAdminServer(t, NewFakeSecretStore(testFields()), nil)
	for _, p := range []string{"chat", "messages"} {
		code, m := adminDo(t, srv, "GET", "/admin/protocols/"+p+"/config", "", true)
		apiKey, _ := m["apiKey"].(map[string]any)
		confirmation, _ := m["confirmation"].(map[string]any)
		if code != 200 || m["upstreamBaseURL"] != "" || apiKey["configured"] != false || apiKey["fingerprint"] != nil ||
			m["generation"] != float64(1) || confirmation["semantics"] != "persist-first" {
			t.Fatalf("%s 未配置视图: %d %v", p, code, m)
		}
	}

	for _, p := range []Protocol{ProtocolChat, ProtocolMessages} {
		baseKey, keyKey := p.slotKeys()
		for name, slot := range map[string]map[string]string{
			"只配 baseURL":    {baseKey: "http://upstream.infra-prod.svc:3000"},
			"只配 key":        {keyKey: "test-chat-key"},
			"origin 带 path": {baseKey: "http://upstream.infra-prod.svc:3000/v1", keyKey: "test-chat-key"},
			"key 首尾空白":      {baseKey: "http://upstream.infra-prod.svc:3000", keyKey: " test-chat-key"},
		} {
			t.Run(string(p)+"/"+name, func(t *testing.T) {
				fields := testFields()
				for k, v := range slot {
					fields[k] = v
				}
				if _, err := StartStore(context.Background(), NewFakeSecretStore(fields), StoreOptions{}); err == nil {
					t.Fatal("非法新槽应启动即拒绝（fail-closed）")
				}

				fake := NewFakeSecretStore(testFields())
				s := startTestStore(t, fake)
				fake.ExternalPatch(slot)
				eventually(t, "非法热载标记源失败", func() bool { return s.Persist().Status == PersistFailed })
				if snap := s.Load(); snap.Generation != 1 || snap.Chat != nil || snap.Messages != nil {
					t.Fatalf("非法热载未保留 LKG: generation=%d", snap.Generation)
				}
			})
		}
	}
}

func TestProtocolSlotKeysAreNotPresetGroups(t *testing.T) {
	for _, p := range []Protocol{ProtocolChat, ProtocolMessages} {
		baseKey, keyKey := p.slotKeys()
		if alias := aliasFromPresetBaseURLKey(baseKey); alias != "" {
			t.Fatalf("%s 被解析成预置组 %q", baseKey, alias)
		}
		// 与协议同名的别名仍是普通预置组，其键不与新槽键重合。
		if PresetBaseURLKey(string(p)) == baseKey || PresetAPIKeyKey(string(p)) == keyKey {
			t.Fatalf("别名 %q 的组键与新槽键冲突", p)
		}
	}

	fields := testFields()
	fields["chat-upstream-base-url"] = "http://slot.example:3000"
	fields["chat-upstream-api-key"] = "test-chat-slot-key"
	fields[PresetBaseURLKey("chat")] = "http://group.example:3000"
	fields[PresetAPIKeyKey("chat")] = "test-chat-group-key"
	srv := newAdminServer(t, NewFakeSecretStore(fields), nil)
	view := getUpstreams(t, srv, "/admin/upstreams")
	if len(view.Groups) != 1 || view.Groups[0].Alias != "chat" || view.Groups[0].KeyFingerprint != KeyFingerprint("test-chat-group-key") {
		t.Fatalf("新槽键不应被列为预置组: %+v", view.Groups)
	}
	if chat := getUpstreams(t, srv, "/admin/protocols/chat/upstreams"); chat.ActiveAlias != nil {
		t.Fatalf("取值不同的同名组不应判为 chat 生效组: %v", *chat.ActiveAlias)
	}
}

func TestProtocolWritesShareGenerationAndKeepAdminConfigShape(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	srv := newAdminServerForStore(t, store)
	before := adminConfigRaw(t, srv, "/admin/config")

	// 未配置槽的部分更新没有另一半可沿用：明确拒绝，Secret 不变。
	if code, m := adminDo(t, srv, "PUT", "/admin/protocols/chat/config", `{"apiKey":"test-chat-key"}`, true); code != 503 || m["code"] != "config_write_rejected" {
		t.Fatalf("未配置槽部分更新: %d %v", code, m)
	}
	code, m := adminDo(t, srv, "PUT", "/admin/protocols/chat/config", `{"upstreamBaseURL":"http://chat.example:3000","apiKey":"test-chat-key"}`, true)
	if code != 200 || m["generation"] != float64(2) || m["upstreamBaseURL"] != "http://chat.example:3000" {
		t.Fatalf("PUT chat: %d %v", code, m)
	}
	code, m = adminDo(t, srv, "POST", "/admin/protocols/messages/upstreams/corp/activate", "", true)
	if code != 200 || m["generation"] != float64(3) || m["upstreamBaseURL"] != "http://upstream.example:3010" {
		t.Fatalf("activate messages: %d %v", code, m)
	}
	if code, _ := adminDo(t, srv, "POST", "/admin/protocols/messages/upstreams/missing/activate", "", true); code != 404 {
		t.Fatalf("未定义别名: %d", code)
	}
	if code, _ := adminDo(t, srv, "GET", "/admin/protocols/other/config", "", true); code != 404 {
		t.Fatalf("未知协议: %d", code)
	}
	if code, _ := adminDo(t, srv, "POST", "/admin/protocols/chat/upstreams/activate", "", true); code != 404 {
		t.Fatalf("缺别名段: %d", code)
	}

	fake.mu.Lock()
	chatKey, messagesKey := string(fake.fields["chat-upstream-api-key"]), string(fake.fields["messages-upstream-api-key"])
	responsesKey := string(fake.fields[SecretKeyUpstreamAPIKey])
	fake.mu.Unlock()
	if chatKey != "test-chat-key" || messagesKey != "test-preset-key-corp" || responsesKey != "test-upstream-key-1" {
		t.Fatalf("Secret 槽: chat=%q messages=%q responses=%q", chatKey, messagesKey, responsesKey)
	}

	// /admin/config 只代表 responses：字段集合与取值不变，generation 是共享的。
	after := adminConfigRaw(t, srv, "/admin/config")
	if keys := sortedKeys(after); !slices.Equal(keys, sortedKeys(before)) ||
		!slices.Equal(keys, []string{"apiKey", "confirmation", "generation", "loadedAt", "persistence", "upstreamBaseURL"}) {
		t.Fatalf("/admin/config 字段集合变化: %v", keys)
	}
	if string(after["upstreamBaseURL"]) != string(before["upstreamBaseURL"]) || string(after["apiKey"]) != string(before["apiKey"]) || string(after["generation"]) != "3" {
		t.Fatalf("/admin/config responses 视图: before=%s after=%s", before, after)
	}
	if same, legacy := adminGetRaw(t, srv, "/admin/protocols/responses/config"), adminGetRaw(t, srv, "/admin/config"); string(same) != string(legacy) {
		t.Fatalf("responses 协议视图应等于 /admin/config: %s vs %s", same, legacy)
	}
}

func TestActiveAliasesPerSlotFollowRenameAndDelete(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	srv := newAdminServerForStore(t, store)
	for _, path := range []string{"/admin/upstreams/corp/activate", "/admin/protocols/chat/upstreams/corp/activate"} {
		if code, m := adminDo(t, srv, "POST", path, "", true); code != 200 {
			t.Fatalf("%s: %d %v", path, code, m)
		}
	}
	assertActive := func(step string, want map[Protocol]string) {
		t.Helper()
		for _, p := range protocols {
			view := getUpstreams(t, srv, "/admin/protocols/"+string(p)+"/upstreams")
			got := ""
			if view.ActiveAlias != nil {
				got = *view.ActiveAlias
			}
			if got != want[p] {
				t.Fatalf("%s: %s activeAlias=%q want %q", step, p, got, want[p])
			}
		}
		// /admin/upstreams 结构不变（旧 CP 严格解码），且与 responses 槽视图逐字节相同。
		legacy := adminGetRaw(t, srv, "/admin/upstreams")
		if string(legacy) != string(adminGetRaw(t, srv, "/admin/protocols/responses/upstreams")) {
			t.Fatalf("%s: /admin/upstreams 应等于 responses 槽视图", step)
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(legacy, &m) != nil || !slices.Equal(sortedKeys(m), []string{"activeAlias", "groups"}) {
			t.Fatalf("%s: /admin/upstreams 字段集合变化: %s", step, legacy)
		}
	}
	assertActive("激活", map[Protocol]string{ProtocolResponses: "corp", ProtocolChat: "corp"})

	generation := store.Load().Generation
	if code, m := adminDo(t, srv, "POST", "/admin/upstreams/corp/rename", `{"newAlias":"corp2"}`, true); code != 200 {
		t.Fatalf("rename: %d %v", code, m)
	}
	assertActive("改名", map[Protocol]string{ProtocolResponses: "corp2", ProtocolChat: "corp2"})
	if code, m := adminDo(t, srv, "DELETE", "/admin/upstreams/corp2", "", true); code != 200 {
		t.Fatalf("delete: %d %v", code, m)
	}
	assertActive("删除", map[Protocol]string{})
	if snap := store.Load(); snap.Generation != generation || snap.Chat == nil || snap.Chat.APIKey != "test-preset-key-corp" {
		t.Fatal("组改名/删除不应触碰任何生效槽")
	}
}

func getUpstreams(t *testing.T, srv *httptest.Server, path string) UpstreamsView {
	t.Helper()
	var view UpstreamsView
	raw := adminGetRaw(t, srv, path)
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode upstreams: %v %s", err, raw)
	}
	return view
}

func adminConfigRaw(t *testing.T, srv *httptest.Server, path string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if raw := adminGetRaw(t, srv, path); json.Unmarshal(raw, &m) != nil {
		t.Fatalf("decode %s: %s", path, raw)
	}
	return m
}

func adminGetRaw(t *testing.T, srv *httptest.Server, path string) []byte {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
	}
	return raw
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestEmptyResponsesKeepsAdminAndOtherProtocolsServing(t *testing.T) {
	for _, messagesConfigured := range []bool{false, true} {
		name := "all-empty"
		if messagesConfigured {
			name = "messages-only"
		}
		t.Run(name, func(t *testing.T) {
			fields := map[string]string{SecretKeyAdminToken: testAdminToken}
			if messagesConfigured {
				fields["messages-upstream-base-url"] = "http://messages.example:3000"
				fields["messages-upstream-api-key"] = "test-messages-key"
			}
			fake := NewFakeSecretStore(fields)
			store := startTestStore(t, fake)
			probeRT := &captureRT{}
			admin := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)})
			admin.probeClient.Transport = probeRT
			srv := httptest.NewServer(admin.Handler())
			defer srv.Close()
			if code, _ := adminDo(t, srv, "GET", "/healthz", "", false); code != http.StatusOK {
				t.Fatalf("/healthz = %d", code)
			}
			client, err := gatewayclient.NewHTTPClient(srv.URL, testAdminToken, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			view, err := client.GetConfig(t.Context())
			if err != nil || view.UpstreamBaseURL != "" || view.APIKey.Configured {
				t.Fatalf("empty config: %+v, %v", view, err)
			}
			for _, health := range []func(context.Context) (gatewayclient.HealthResult, error){client.GetHealth, client.Probe} {
				result, err := health(t.Context())
				if err != nil || result.StatusCode != http.StatusServiceUnavailable || result.View.Status != "upstream-error" || result.View.Detail == nil || *result.View.Detail != "responses 槽未配置，未探测" {
					t.Fatalf("unconfigured health: %+v, %v", result, err)
				}
			}
			if probeRT.count() != 0 {
				t.Fatal("unconfigured Responses must not be probed")
			}
			rt := &captureRT{}
			dp := httptest.NewServer(NewDataPlane(store, DataPlaneOptions{Transport: rt}))
			defer dp.Close()
			for _, route := range []struct{ method, path string }{
				{"POST", "/v1/responses"}, {"POST", "/v1/chat/completions"}, {"GET", "/v1/models"}, {"POST", "/v1/messages"},
			} {
				req, err := http.NewRequest(route.method, dp.URL+route.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := dp.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if messagesConfigured && route.path == "/v1/messages" {
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK || rt.count() != 1 || rt.at(0).URL.Host != "messages.example:3000" {
						t.Fatalf("configured Messages: status=%d, upstream=%d", resp.StatusCode, rt.count())
					}
					continue
				}
				var body map[string]string
				err = json.NewDecoder(resp.Body).Decode(&body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusServiceUnavailable || body["code"] != "protocol_not_configured" || rt.count() != 0 {
					t.Fatalf("%s: status=%d, body=%v, upstream=%d, error=%v", route.path, resp.StatusCode, body, rt.count(), err)
				}
			}
			view, err = client.UpdateConfig(t.Context(), gatewayclient.ConfigUpdate{
				UpstreamBaseURL: ptr("http://responses.example:3000"), APIKey: ptr("test-responses-key"),
			})
			if err != nil || view.UpstreamBaseURL != "http://responses.example:3000" || !view.APIKey.Configured {
				t.Fatalf("configure empty Responses: %+v, %v", view, err)
			}
			data, _, err := fake.Get(t.Context())
			if err != nil || string(data.Fields[SecretKeyUpstreamBaseURL]) != view.UpstreamBaseURL || store.Load().Responses == nil {
				t.Fatal("successful config must be persisted and published")
			}
		})
	}
}
