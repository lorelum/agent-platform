package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
)

type countedReadSecret struct {
	*FakeSecretStore
	gets     atomic.Int32
	patches  atomic.Int32
	afterGet func()
}

func (s *countedReadSecret) Get(ctx context.Context) (SecretData, string, error) {
	s.gets.Add(1)
	d, rv, err := s.FakeSecretStore.Get(ctx)
	if s.afterGet != nil {
		s.afterGet()
	}
	return d, rv, err
}
func (s *countedReadSecret) Patch(ctx context.Context, set map[string][]byte, remove []string, rv string) (SecretData, string, error) {
	s.patches.Add(1)
	return s.FakeSecretStore.Patch(ctx, set, remove, rv)
}
func startCountedReadStore(t *testing.T, secret *countedReadSecret) *Store {
	t.Helper()
	store, err := StartStore(context.Background(), secret, StoreOptions{Matrix: UpstreamMatrixPolicy{Permissive: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	eventually(t, "watch established", func() bool { return secret.WatcherCount() > 0 })
	secret.gets.Store(0)
	return store
}
func readTestClient(t *testing.T, a *AdminPlane) *gatewayclient.HTTPClient {
	t.Helper()
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	c, err := gatewayclient.NewHTTPClient(srv.URL, srv.URL, testAdminToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func assertReadError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var e *gatewayclient.Error
	if !errors.As(err, &e) || e.Status != status || e.Code != code {
		t.Fatalf("got %v (%+v), want %d %s", err, e, status, code)
	}
}
func TestReadGroupsSnapshotAndFiltering(t *testing.T) {
	fields := testFields()
	fields[SecretKeyUpstreamBaseURL] = "https://active.example"
	fields[SecretKeyUpstreamAPIKey] = "canary-safe-key"
	fields[PresetBaseURLKey("z")] = " https://active.example:443/ "
	fields[PresetAPIKeyKey("z")] = " canary-safe-key "
	fields[PresetBaseURLKey("a")] = "https://active.example"
	fields[PresetAPIKeyKey("a")] = "canary-safe-key"
	for alias, base := range map[string]string{
		"incomplete": "https://valid.example", "bad": "https://user:canary-URL-secret@valid.example",
		"query": "https://valid.example?canary-URL-secret", "path": "https://valid.example/path",
		"fragment": "https://valid.example#canary-URL-secret", "ipv6": "https://[::1]",
		"private": "https://127.0.0.1", "httpip": "http://8.8.8.8:3000", "httpport": "http://valid.example:80",
		"httpsport": "https://valid.example:444", "INVALID": "https://valid.example",
	} {
		fields[PresetBaseURLKey(alias)] = base
		if alias != "incomplete" {
			fields[PresetAPIKeyKey(alias)] = "canary-invalid-key"
		}
	}
	secret := &countedReadSecret{FakeSecretStore: NewFakeSecretStore(fields)}
	store, err := StartStore(context.Background(), secret, StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	// Change memory *during* the one Secret GET: the view must use ingress capture.
	captured := store.Load()
	other := *captured
	other.Responses = &UpstreamSlot{Origin: captured.Responses.Origin, APIKey: "other-key"}
	secret.afterGet = func() { store.snap.Store(&other) }
	before := secret.gets.Load()
	client := readTestClient(t, NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)}))
	view, err := client.ListUpstreams(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if secret.gets.Load() != before+1 || len(view.Groups) != 2 || view.Groups[0].Alias != "a" || view.ActiveAlias == nil || *view.ActiveAlias != "a" {
		t.Fatalf("view=%+v gets=%d", view, secret.gets.Load()-before)
	}
	if view.Groups[1].BaseURL != "https://active.example" || view.Groups[1].KeyFingerprint != KeyFingerprint("canary-safe-key") {
		t.Fatalf("normalization %+v", view)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "canary-") || secret.patches.Load() != 0 {
		t.Fatalf("leak/mutation: %s", raw)
	}
	// No snapshot is not an error for a valid Secret listing.
	secret.afterGet = nil
	store.snap.Store(nil)
	view, err = client.ListUpstreams(context.Background())
	if err != nil || len(view.Groups) != 2 || view.ActiveAlias != nil {
		t.Fatalf("no snapshot: %+v %v", view, err)
	}
	_, err = client.FetchUpstreamModels(context.Background(), "", "responses")
	assertReadError(t, err, 503, "upstream_not_configured")
	secret.mu.Lock()
	secret.fields = map[string][]byte{}
	secret.mu.Unlock()
	view, err = client.ListUpstreams(context.Background())
	if err != nil || view.Groups == nil || len(view.Groups) != 0 {
		t.Fatalf("empty: %+v %v", view, err)
	}
}
func TestReadSecretAndAliasFailures(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	client := readTestClient(t, NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil), ReadTimeout: 20 * time.Millisecond}))
	for _, op := range []string{"list", "alias"} {
		for _, tc := range []struct {
			err    error
			status int
			code   string
		}{
			{ErrSecretNotFound, 503, "upstream_not_configured"},
			{errors.New("canary-secret-api-error"), 503, "upstream_config_unavailable"},
			{context.DeadlineExceeded, 504, "upstream_config_timeout"},
		} {
			fake.FailNextGet(tc.err)
			var err error
			if op == "list" {
				_, err = client.ListUpstreams(context.Background())
			} else {
				_, err = client.FetchUpstreamModels(context.Background(), "a", "responses")
			}
			assertReadError(t, err, tc.status, tc.code)
			if strings.Contains(err.Error(), "canary") {
				t.Fatal("leaked Secret error")
			}
		}
	}
	_, err := client.FetchUpstreamModels(context.Background(), "missing", "responses")
	assertReadError(t, err, 404, "upstream_alias_not_found")
	fake.mu.Lock()
	fake.fields[PresetBaseURLKey("invalid")] = []byte("https://canary:key@bad.example")
	fake.fields[PresetAPIKeyKey("invalid")] = []byte("key")
	fake.mu.Unlock()
	_, err = client.FetchUpstreamModels(context.Background(), "invalid", "responses")
	assertReadError(t, err, 502, "upstream_config_invalid")
	fake.DelayGet = time.Second
	_, err = client.ListUpstreams(context.Background())
	assertReadError(t, err, 504, "upstream_config_timeout")
}
func TestModelsStatusBodyAndSecurity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
		code   string
	}{
		{"minimal", 200, `{"data":[{"id":" m "},{"id":""},{"id":"m","apiKey":"canary"}],"secret":"canary"}`, 200, ""},
		{"auth401", 401, "canary", 502, "upstream_auth_failed"}, {"auth403", 403, "canary", 502, "upstream_auth_failed"},
		{"404", 404, "canary", 502, "upstream_endpoint_unsupported"}, {"405", 405, "canary", 502, "upstream_endpoint_unsupported"},
		{"500", 500, "canary", 502, "upstream_unreachable"}, {"redirect", 302, "canary", 502, "upstream_unreachable"},
		{"malformed", 200, "bad canary", 502, "upstream_unreachable"}, {"empty", 200, `{"data":[]}`, 502, "upstream_unreachable"},
		{"wrong-id", 200, `{"data":[{"id":123}]}`, 502, "upstream_unreachable"},
		{"second-json", 200, `{"data":[{"id":"m"}]} {}`, 502, "upstream_unreachable"},
		{"garbage", 200, `{"data":[{"id":"m"}]}canary`, 502, "upstream_unreachable"},
		{"oversize-tail", 200, `{"data":[{"id":"m"}]}` + strings.Repeat(" ", 1<<20), 502, "upstream_unreachable"},
		{"exact-limit", 200, `{"data":[{"id":"m"}]}` + strings.Repeat(" ", (1<<20)-len(`{"data":[{"id":"m"}]}`)), 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "GET" || r.URL.Path != "/v1/models" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer canary-key" || r.Header.Get("Accept") != "application/json" {
					t.Errorf("wrong request %s %s %v", r.Method, r.URL, r.Header)
				}
				w.Header().Set("Location", "http://invalid.example/leak")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer up.Close()
			fields := testFields()
			fields[SecretKeyUpstreamBaseURL] = up.URL
			fields[SecretKeyUpstreamAPIKey] = "canary-key"
			var logs bytes.Buffer
			a := NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil), Log: log.New(&logs, "", 0)})
			if a.modelsClient.Transport.(*http.Transport).Proxy != nil {
				t.Fatal("environment proxy enabled")
			}
			client := readTestClient(t, a)
			view, err := client.FetchUpstreamModels(context.Background(), "", "responses")
			if tc.want == 200 {
				if err != nil || len(view.Models) == 0 || view.Models[0].ID != "m" {
					t.Fatalf("view=%+v err=%v", view, err)
				}
				raw, _ := json.Marshal(view)
				if strings.Contains(string(raw), "canary") {
					t.Fatal("leak")
				}
				if tc.name == "minimal" && len(view.Models) != 2 {
					t.Fatal("duplicates changed")
				}
			} else {
				assertReadError(t, err, tc.want, tc.code)
			}
			if calls.Load() != 1 || strings.Contains(logs.String(), "canary") {
				t.Fatalf("retry/leak: calls=%d logs=%s", calls.Load(), logs.String())
			}
		})
	}
}
func TestModelsTimeoutAndCancellation(t *testing.T) {
	for _, bodyStall := range []bool{false, true} {
		t.Run(map[bool]string{false: "headers", true: "body"}[bodyStall], func(t *testing.T) {
			entered := make(chan struct{})
			canceled := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				if bodyStall {
					w.WriteHeader(200)
					_, _ = io.WriteString(w, `{"data":[`)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
				close(canceled)
			}))
			defer up.Close()
			fields := testFields()
			fields[SecretKeyUpstreamBaseURL] = up.URL
			a := NewAdminPlane(startTestStore(t, NewFakeSecretStore(fields)), AdminOptions{Exec: NewExecAuth(nil), ModelsTimeout: 25 * time.Millisecond})
			_, err := readTestClient(t, a).FetchUpstreamModels(context.Background(), "", "responses")
			assertReadError(t, err, 504, "upstream_timeout")
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("upstream was not canceled")
			}
		})
	}
	// Cancellation before entry must not cause Secret or upstream I/O.
	secret := &countedReadSecret{FakeSecretStore: NewFakeSecretStore(testFields())}
	store := startCountedReadStore(t, secret)
	a := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/admin/upstream-models?alias=a", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	rr := httptest.NewRecorder()
	a.Handler().ServeHTTP(rr, req)
	if secret.gets.Load() != 0 {
		t.Fatal("canceled request read Secret")
	}
}
func TestAliasReadsNeverActivateAndCaptureConcurrentWrites(t *testing.T) {
	for _, operation := range []string{"none", "rename", "replace", "delete"} {
		t.Run(operation, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer key-b" {
					t.Errorf("captured key changed")
				}
				close(entered)
				<-release
				_, _ = io.WriteString(w, `{"data":[{"id":"b"}]}`)
			}))
			defer upB.Close()
			upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"data":[{"id":"a"}]}`) }))
			defer upA.Close()
			fields := testFields()
			fields[SecretKeyUpstreamBaseURL] = upA.URL
			fields[SecretKeyUpstreamAPIKey] = "key-a"
			fields[PresetBaseURLKey("a")] = upA.URL
			fields[PresetAPIKeyKey("a")] = "key-a"
			fields[PresetBaseURLKey("b")] = upB.URL
			fields[PresetAPIKeyKey("b")] = "key-b"
			fake := NewFakeSecretStore(fields)
			secret := &countedReadSecret{FakeSecretStore: fake}
			store := startCountedReadStore(t, secret)
			before := *store.Load()
			persist := store.Persist()
			metrics := store.Metrics()
			rv := secretRV(t, fake)
			client := readTestClient(t, NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)}))
			done := make(chan error, 1)
			go func() {
				v, e := client.FetchUpstreamModels(context.Background(), "b", "responses")
				if e == nil && (len(v.Models) != 1 || v.Models[0].ID != "b") {
					e = errors.New("wrong captured models")
				}
				done <- e
			}()
			<-entered
			switch operation {
			case "rename":
				_, err := client.RenameUpstreamGroup(context.Background(), "b", "c")
				if err != nil {
					t.Fatal(err)
				}
			case "replace":
				_, err := client.PutUpstreamGroup(context.Background(), "b", upA.URL, "key-new")
				if err != nil {
					t.Fatal(err)
				}
			case "delete":
				_, err := client.DeleteUpstreamGroup(context.Background(), "b")
				if err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, *store.Load()) || (operation == "none" && !reflect.DeepEqual(persist, store.Persist())) || metrics.SwitchAdmin != store.Metrics().SwitchAdmin {
				t.Fatal("query/group write changed active state")
			}
			if operation == "none" && (secret.patches.Load() != 0 || secretRV(t, fake) != rv || secret.gets.Load() != 1) {
				t.Fatalf("read mutation/I/O counts %d %d", secret.patches.Load(), secret.gets.Load())
			}
			if operation == "delete" || operation == "rename" {
				_, err := client.FetchUpstreamModels(context.Background(), "b", "responses")
				assertReadError(t, err, 404, "upstream_alias_not_found")
			}
			if operation == "replace" {
				view, err := client.FetchUpstreamModels(context.Background(), "b", "responses")
				if err != nil || view.Models[0].ID != "a" {
					t.Fatalf("next read should see replacement: %+v %v", view, err)
				}
			}
			groups, err := client.ListUpstreams(context.Background())
			if err != nil || groups.ActiveAlias == nil || *groups.ActiveAlias != "a" {
				t.Fatalf("active changed: %+v %v", groups, err)
			}
			rr := httptest.NewRecorder()
			NewDataPlane(store, DataPlaneOptions{}).ServeHTTP(rr, httptest.NewRequest("GET", "/v1/models", nil))
			if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"a"`) {
				t.Fatalf("next data request switched: %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}
func TestReadListResponseLimit(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	fake.mu.Lock()
	fake.fields[PresetBaseURLKey("huge")] = []byte("https://" + strings.Repeat("a", 1<<20) + ".example")
	fake.fields[PresetAPIKeyKey("huge")] = []byte("key")
	fake.mu.Unlock()
	_, err := readTestClient(t, NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)})).ListUpstreams(context.Background())
	assertReadError(t, err, 503, "upstream_config_unavailable")
}

func TestReadManagementAuthenticationAndIngressShape(t *testing.T) {
	secret := &countedReadSecret{FakeSecretStore: NewFakeSecretStore(testFields())}
	store := startCountedReadStore(t, secret)
	admin := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil)}).Handler()
	for _, path := range []string{"/admin/upstreams", "/admin/upstream-models?alias=a"} {
		for _, auth := range []string{"", "Bearer wrong-admin-canary"} {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("Authorization", auth)
			rr := httptest.NewRecorder()
			admin.ServeHTTP(rr, req)
			if rr.Code != 401 || !strings.Contains(rr.Body.String(), `"unauthorized"`) || strings.Contains(rr.Body.String(), "canary") {
				t.Fatalf("auth: %d %s", rr.Code, rr.Body.String())
			}
		}
	}
	for _, alias := range []string{"INVALID", "a%2Fb", strings.Repeat("a", 64)} {
		req := httptest.NewRequest("GET", "/admin/upstream-models?alias="+alias, nil)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		rr := httptest.NewRecorder()
		admin.ServeHTTP(rr, req)
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), `"invalid_argument"`) {
			t.Fatalf("alias ingress: %d %s", rr.Code, rr.Body.String())
		}
	}
	if secret.gets.Load() != 0 || secret.patches.Load() != 0 {
		t.Fatal("rejected ingress caused Secret I/O")
	}
	for _, path := range []string{"/admin/upstreams", "/admin/upstream-models"} {
		req := httptest.NewRequest("POST", path, nil)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		rr := httptest.NewRecorder()
		admin.ServeHTTP(rr, req)
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), `"not_found"`) {
			t.Fatal("management method whitelist changed")
		}
		rr = httptest.NewRecorder()
		NewDataPlane(store, DataPlaneOptions{}).ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 404 {
			t.Fatal("management read leaked into data plane")
		}
	}
}

func TestModelsTotalBudgetIncludesSecretAndCallerCancellation(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done(); close(canceled) }))
	defer up.Close()
	fields := testFields()
	fields[PresetBaseURLKey("a")] = up.URL
	fields[PresetAPIKeyKey("a")] = "key"
	fake := NewFakeSecretStore(fields)
	store := startTestStore(t, fake)
	// Secret GET takes part of the total budget, not a separate additional budget.
	fake.DelayGet = 15 * time.Millisecond
	admin := NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(nil), ReadTimeout: 40 * time.Millisecond, ModelsTimeout: time.Second})
	client := readTestClient(t, admin)
	started := time.Now()
	_, err := client.FetchUpstreamModels(context.Background(), "a", "responses")
	assertReadError(t, err, 504, "upstream_timeout")
	if time.Since(started) > 500*time.Millisecond {
		t.Fatal("total read budget ignored")
	}
	select {
	case <-entered:
	default:
		t.Fatal("Secret delay consumed entire budget unexpectedly")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream was not canceled")
	}
}
