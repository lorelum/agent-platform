package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
)

// catalogUpstream 是 httptest 上游，记录调用次数，用于断言零触达、单槽命中与分页次数。
type catalogUpstream struct {
	*httptest.Server
	calls atomic.Int32
}

func newCatalogUpstream(t *testing.T, handle http.HandlerFunc) *catalogUpstream {
	t.Helper()
	u := &catalogUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.calls.Add(1)
		handle(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

// openAIModelsHandler 断言 OpenAI 目录请求（GET /v1/models，Bearer，无查询参数），固定单页响应。
// 响应携带 has_more=true：OpenAI 目录不得翻页。
func openAIModelsHandler(t *testing.T, key, id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.URL.RawQuery != "" ||
			r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("x-api-key") != "" {
			t.Errorf("openai catalog request %s %s?%s headers=%v", r.Method, r.URL.Path, r.URL.RawQuery, r.Header)
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"`+id+`"}],"has_more":true,"last_id":"ignored"}`)
	}
}

// anthropicModelsHandler 断言 Anthropic 目录请求（x-api-key + anthropic-version，limit=1000，after_id 游标），
// 按游标返回 pages 中的页；未知游标即测试失败。
func anthropicModelsHandler(t *testing.T, key string, pages map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || q.Get("limit") != "1000" ||
			r.Header.Get("x-api-key") != key || r.Header.Get("anthropic-version") != anthropicVersion || r.Header.Get("Authorization") != "" {
			t.Errorf("anthropic catalog request %s %s headers=%v", r.Method, r.URL.String(), r.Header)
		}
		body, ok := pages[q.Get("after_id")]
		if !ok {
			t.Errorf("unexpected cursor %q", q.Get("after_id"))
			body = `{"data":[],"has_more":false}`
		}
		_, _ = io.WriteString(w, body)
	}
}

func setProtocolSlot(fields map[string]string, p Protocol, base, key string) {
	baseKey, keyKey := p.slotKeys()
	fields[baseKey], fields[keyKey] = base, key
}

func modelIDs(models []gatewayclient.UpstreamModel) []string {
	ids := make([]string, 0, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids
}

// 三协议默认槽与预置组：目录方式由协议决定；同组两种协议各走各的目录；查询不激活、不改生效槽。
func TestCatalogProtocolSelectsSlotAndCatalogStyle(t *testing.T) {
	rsp := newCatalogUpstream(t, openAIModelsHandler(t, "rsp-key", "rsp-model"))
	chat := newCatalogUpstream(t, openAIModelsHandler(t, "chat-key", "chat-model"))
	msg := newCatalogUpstream(t, anthropicModelsHandler(t, "msg-key", map[string]string{
		"":  `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`,
		"a": `{"data":[{"id":"b"},{"id":"a"}],"has_more":true,"last_id":"b"}`,
		"b": `{"data":[{"id":"c"}],"has_more":false,"last_id":"c"}`,
	}))
	openAI := openAIModelsHandler(t, "dual-key", "dual-model")
	anthropic := anthropicModelsHandler(t, "dual-key", map[string]string{
		"": `{"data":[{"id":"dual-model"}],"has_more":false,"last_id":"dual-model"}`,
	})
	dual := newCatalogUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			anthropic(w, r)
			return
		}
		openAI(w, r)
	})
	fields := testFields()
	setProtocolSlot(fields, ProtocolResponses, rsp.URL, "rsp-key")
	setProtocolSlot(fields, ProtocolChat, chat.URL, "chat-key")
	setProtocolSlot(fields, ProtocolMessages, msg.URL, "msg-key")
	fields[PresetBaseURLKey("dual")], fields[PresetAPIKeyKey("dual")] = dual.URL, "dual-key"
	store := startTestStore(t, NewFakeSecretStore(fields))
	client := readTestClient(t, NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)}))
	before := store.Load()

	for _, tc := range []struct {
		name, alias, protocol string
		want                  []string
	}{
		{"默认 responses 槽", "", "responses", []string{"rsp-model"}},
		{"默认 chat 槽", "", "chat", []string{"chat-model"}},
		{"默认 messages 槽：逐页、保序、不去重", "", "messages", []string{"a", "b", "a", "c"}},
		{"预置组按 chat 查询", "dual", "chat", []string{"dual-model"}},
		{"预置组按 messages 查询", "dual", "messages", []string{"dual-model"}},
	} {
		view, err := client.FetchUpstreamModels(context.Background(), tc.alias, tc.protocol)
		if err != nil || !slices.Equal(modelIDs(view.Models), tc.want) {
			t.Fatalf("%s: models=%v err=%v", tc.name, modelIDs(view.Models), err)
		}
	}
	if rsp.calls.Load() != 1 || chat.calls.Load() != 1 || msg.calls.Load() != 3 || dual.calls.Load() != 2 {
		t.Fatalf("calls rsp=%d chat=%d msg=%d dual=%d", rsp.calls.Load(), chat.calls.Load(), msg.calls.Load(), dual.calls.Load())
	}
	after := store.Load()
	if after.Generation != before.Generation || after.Responses.Origin.String() != rsp.URL || after.Responses.APIKey != "rsp-key" ||
		after.Chat.Origin.String() != chat.URL || after.Messages.Origin.String() != msg.URL {
		t.Fatalf("query mutated active slots: generation %d -> %d", before.Generation, after.Generation)
	}
}

// 未配置的协议只报未配置，不借用 responses 槽；预置组查询不依赖协议槽配置。
func TestCatalogUnconfiguredProtocolDoesNotBorrowOtherSlot(t *testing.T) {
	rsp := newCatalogUpstream(t, openAIModelsHandler(t, "rsp-key", "rsp-model"))
	fields := testFields()
	setProtocolSlot(fields, ProtocolResponses, rsp.URL, "rsp-key")
	client := readTestClient(t, NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil)}))
	for _, p := range []string{"chat", "messages"} {
		_, err := client.FetchUpstreamModels(context.Background(), "", p)
		assertReadError(t, err, 503, "upstream_not_configured")
	}
	if rsp.calls.Load() != 0 {
		t.Fatalf("unconfigured protocol borrowed responses slot: calls=%d", rsp.calls.Load())
	}
}

// 显式空、未知、大小写不符或重复的 protocol 在网关边界 400，上游零触达；缺省 protocol 保持 responses。
func TestCatalogInvalidProtocolRejectedBeforeUpstream(t *testing.T) {
	up := newCatalogUpstream(t, openAIModelsHandler(t, "test-upstream-key-1", "m"))
	fields := testFields()
	fields[SecretKeyUpstreamBaseURL] = up.URL
	fields[PresetBaseURLKey("corp")], fields[PresetAPIKeyKey("corp")] = up.URL, "test-upstream-key-1"
	srv := newAdminServer(t, NewFakeSecretStore(fields), nil)
	if code, m := adminDo(t, srv, "GET", "/admin/upstream-models", "", true); code != http.StatusOK || m["models"] == nil {
		t.Fatalf("缺省 protocol 应保持 responses: %d %v", code, m)
	}
	for _, path := range []string{
		"/admin/upstream-models?protocol=",
		"/admin/upstream-models?protocol=bogus",
		"/admin/upstream-models?protocol=Chat",
		"/admin/upstream-models?protocol=chat&protocol=messages",
		"/admin/upstream-models?alias=corp&protocol=",
	} {
		if code, m := adminDo(t, srv, "GET", path, "", true); code != http.StatusBadRequest || m["code"] != "invalid_argument" {
			t.Fatalf("%s: %d %v", path, code, m)
		}
	}
	if up.calls.Load() != 1 {
		t.Fatalf("invalid protocol reached upstream: calls=%d", up.calls.Load())
	}
}

// Anthropic 分页失败闭合：游标缺失/不前进、非布尔 has_more、跨页累计超过 1MiB 时整体失败，不返回部分结果。
func TestAnthropicCatalogPaginationFailsClosed(t *testing.T) {
	big := strings.Repeat(" ", 600<<10)
	for _, tc := range []struct {
		name  string
		pages map[string]string
	}{
		{"has_more 无游标", map[string]string{"": `{"data":[{"id":"a"}],"has_more":true}`}},
		{"游标不前进", map[string]string{
			"":  `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`,
			"a": `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`,
		}},
		{"has_more 缺失", map[string]string{"": `{"data":[{"id":"a"}]}`}},
		{"has_more null", map[string]string{"": `{"data":[{"id":"a"}],"has_more":null}`}},
		{"has_more 非布尔", map[string]string{"": `{"data":[{"id":"a"}],"has_more":"yes","last_id":"a"}`}},
		{"1MiB 跨页累计", map[string]string{
			"":  `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}` + big,
			"a": `{"data":[{"id":"b"}],"has_more":false}` + big,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newCatalogUpstream(t, anthropicModelsHandler(t, "msg-key", tc.pages))
			fields := testFields()
			setProtocolSlot(fields, ProtocolMessages, up.URL, "msg-key")
			client := readTestClient(t, NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil)}))
			view, err := client.FetchUpstreamModels(context.Background(), "", "messages")
			assertReadError(t, err, 502, "upstream_unreachable")
			if len(view.Models) != 0 {
				t.Fatalf("partial result returned: %v", modelIDs(view.Models))
			}
		})
	}
}

// 总预算跨页共享：第一页耗时 700ms 后，第二页只剩余下约 300ms（总预算 1s），不得重新获得 ModelsTimeout（800ms）。
func TestAnthropicCatalogSharesTotalBudgetAcrossPages(t *testing.T) {
	up := newCatalogUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after_id") == "" {
			time.Sleep(700 * time.Millisecond)
			_, _ = io.WriteString(w, `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`)
			return
		}
		<-r.Context().Done()
	})
	fields := testFields()
	setProtocolSlot(fields, ProtocolMessages, up.URL, "msg-key")
	a := NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil), ReadTimeout: time.Second, ModelsTimeout: 800 * time.Millisecond})
	started := time.Now()
	_, err := readTestClient(t, a).FetchUpstreamModels(context.Background(), "", "messages")
	elapsed := time.Since(started)
	assertReadError(t, err, 504, "upstream_timeout")
	if elapsed > 1300*time.Millisecond {
		t.Fatalf("per-page budget reset: elapsed %s", elapsed)
	}
}

// 数据面 GET /v1/models：protocol 只选槽不转发；入站凭据不泄漏；messages 注入 x-api-key 与默认版本头。
func TestDataPlaneModelsSelectsProtocolSlot(t *testing.T) {
	rt := &captureRT{}
	fields := testFields()
	setProtocolSlot(fields, ProtocolChat, "http://chat.example:3000", "chat-key")
	setProtocolSlot(fields, ProtocolMessages, "http://messages.example:3000", "msg-key")
	dp := httptest.NewServer(NewDataPlane(startTestStore(t, NewFakeSecretStore(fields)), DataPlaneOptions{Transport: rt}))
	defer dp.Close()
	get := func(base, path string, hdr map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	for _, tc := range []struct {
		name, path, host, query, auth, xKey, version string
		hdr                                          map[string]string
	}{
		{"缺省 responses 剥离入站凭据", "/v1/models", "upstream.example:3000", "", "Bearer test-upstream-key-1", "", "",
			map[string]string{"Authorization": "Bearer client-token", "x-api-key": "client-key"}},
		{"responses 原样保留已有查询编码", "/v1/models?b=two%20words&a=%2f", "upstream.example:3000", "b=two%20words&a=%2f", "Bearer test-upstream-key-1", "", "", nil},
		{"chat 只删除编码后的协议参数", "/v1/models?b=two%20words&pro%74ocol=chat&a=%2f", "chat.example:3000", "b=two%20words&a=%2f", "Bearer chat-key", "", "", nil}, {"chat 保留其他查询参数", "/v1/models?protocol=chat&limit=5", "chat.example:3000", "limit=5", "Bearer chat-key", "", "",
			map[string]string{"Authorization": "Bearer client-token"}},
		{"messages 注入 x-api-key 与默认版本", "/v1/models?protocol=messages", "messages.example:3000", "", "", "msg-key", "2023-06-01",
			map[string]string{"x-api-key": "client-key"}},
		{"messages 保留客户端版本头", "/v1/models?protocol=messages", "messages.example:3000", "", "", "msg-key", "2024-01-01",
			map[string]string{"anthropic-version": "2024-01-01"}},
	} {
		before := rt.count()
		if code, body := get(dp.URL, tc.path, tc.hdr); code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.name, code, body)
		}
		if rt.count() != before+1 {
			t.Fatalf("%s: upstream calls=%d", tc.name, rt.count()-before)
		}
		out := rt.at(before)
		if out.URL.Host != tc.host || out.URL.RawQuery != tc.query || out.Header.Get("Authorization") != tc.auth ||
			out.Header.Get("x-api-key") != tc.xKey || out.Header.Get("anthropic-version") != tc.version {
			t.Fatalf("%s: host=%s query=%q auth=%q x-api-key=%q version=%q", tc.name, out.URL.Host, out.URL.RawQuery,
				out.Header.Get("Authorization"), out.Header.Get("x-api-key"), out.Header.Get("anthropic-version"))
		}
	}

	before := rt.count()
	for _, path := range []string{"/v1/models?protocol=", "/v1/models?protocol=other", "/v1/models?protocol=chat&protocol=chat"} {
		if code, body := get(dp.URL, path, nil); code != http.StatusBadRequest || !strings.Contains(body, `"code":"invalid_argument"`) {
			t.Fatalf("%s: %d %s", path, code, body)
		}
	}
	if rt.count() != before {
		t.Fatal("invalid protocol reached upstream")
	}

	// messages 未配置时返回未配置错误，不借用 responses 槽。
	rtUnset := &captureRT{}
	unset := httptest.NewServer(NewDataPlane(startTestStore(t, NewFakeSecretStore(testFields())), DataPlaneOptions{Transport: rtUnset}))
	defer unset.Close()
	if code, body := get(unset.URL, "/v1/models?protocol=messages", nil); code != http.StatusServiceUnavailable || !strings.Contains(body, `"code":"protocol_not_configured"`) || rtUnset.count() != 0 {
		t.Fatalf("unconfigured messages: %d %s upstream=%d", code, body, rtUnset.count())
	}
}

func TestOpenAICatalogIgnoresAnthropicMetadata(t *testing.T) {
	up := newCatalogUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"model-a"}],"has_more":"vendor-value","last_id":{"vendor":true}}`)
	})
	fields := testFields()
	setProtocolSlot(fields, ProtocolResponses, up.URL, "test-key")
	setProtocolSlot(fields, ProtocolChat, up.URL, "test-key")
	client := readTestClient(t, NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil)}))
	for _, protocol := range []string{"responses", "chat"} {
		view, err := client.FetchUpstreamModels(t.Context(), "", protocol)
		if err != nil || !slices.Equal(modelIDs(view.Models), []string{"model-a"}) {
			t.Fatalf("%s: ignored extension fields changed OpenAI decoding: %+v, %v", protocol, view, err)
		}
	}
	if up.calls.Load() != 2 {
		t.Fatalf("OpenAI catalog must remain single-page: calls=%d", up.calls.Load())
	}
}
