package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/gateway"
	"github.com/lorelum/agent-platform/internal/gatewayclient"
	"sigs.k8s.io/yaml"
)

// Real REST Secret adapter -> Store -> AdminPlane -> HTTPClient -> CP HTTP.
// No Kubernetes integration is installed on CP; it cannot silently fall back.
func TestGatewayOwnedReadsThroughCP(t *testing.T) {
	const key = "synthetic-canary-upstream-key"
	var upstreamStatus atomic.Int32
	upstreamStatus.Store(200)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/v1/models" || r.URL.RawQuery != "" {
			t.Errorf("incorrect upstream request")
		}
		status := int(upstreamStatus.Load())
		w.WriteHeader(status)
		if status == 200 {
			_, _ = io.WriteString(w, `{"data":[{"id":" model-a "},{"id":""}],"credential":"`+key+`"}`)
		} else {
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		}
	}))
	defer up.Close()
	fields := map[string][]byte{
		gateway.SecretKeyUpstreamBaseURL: []byte(up.URL), gateway.SecretKeyUpstreamAPIKey: []byte(key), gateway.SecretKeyAdminToken: []byte("synthetic-admin-token"),
		gateway.PresetBaseURLKey("relay"): []byte(up.URL), gateway.PresetAPIKeyKey("relay"): []byte(key),
		gateway.PresetBaseURLKey("invalid"): []byte("https://user:" + key + "@bad.example"), gateway.PresetAPIKeyKey("invalid"): []byte(key),
	}
	var secretStatus atomic.Int32
	secretStatus.Store(200)
	var secretReads atomic.Int32
	var patches atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "true" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.Method != "GET" {
			patches.Add(1)
			w.WriteHeader(405)
			return
		}
		secretReads.Add(1)
		status := int(secretStatus.Load())
		w.WriteHeader(status)
		if status == 200 {
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]string{"resourceVersion": "1"}, "data": fields})
		} else {
			_, _ = io.WriteString(w, key)
		}
	}))
	defer api.Close()
	tokenFile := filepath.Join(t.TempDir(), "sa-token")
	if err := os.WriteFile(tokenFile, []byte("synthetic-sa-token"), 0600); err != nil {
		t.Fatal(err)
	}
	secret, err := gateway.NewK8sRESTStore(api.URL, "agents", "llm-gateway-secrets", tokenFile, "")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	store, err := gateway.StartStore(context.Background(), secret, gateway.StoreOptions{Matrix: gateway.UpstreamMatrixPolicy{Permissive: true}, Log: log.New(&logs, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	admin := httptest.NewServer(gateway.NewAdminPlane(store, gateway.AdminOptions{Exec: gateway.NewExecAuth(nil), Log: log.New(&logs, "", 0)}).Handler())
	defer admin.Close()
	client, err := gatewayclient.NewHTTPClient(admin.URL, "synthetic-admin-token", admin.Client())
	if err != nil {
		t.Fatal(err)
	}
	cp := newTestServer(t, "cp-token")
	cp.gateway = client
	cp.logger = slog.New(slog.NewTextHandler(&logs, nil))
	before := secretReads.Load()
	rec := doReq(t, cp.Handler(), "GET", "/v1/gateway/upstreams", "cp-token")
	if rec.Code != 200 || secretReads.Load() != before+1 || strings.Contains(rec.Body.String(), key) {
		t.Fatalf("list %d %s", rec.Code, rec.Body.String())
	}
	var groups gatewayclient.UpstreamsView
	if json.Unmarshal(rec.Body.Bytes(), &groups) != nil || len(groups.Groups) != 1 || groups.ActiveAlias == nil || *groups.ActiveAlias != "relay" {
		t.Fatalf("invalid groups %s", rec.Body.String())
	}
	rec = doReq(t, cp.Handler(), "GET", "/v1/gateway/protocols/chat/upstreams", "cp-token")
	var chatGroups gatewayclient.UpstreamsView
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &chatGroups) != nil || len(chatGroups.Groups) != 1 || chatGroups.ActiveAlias != nil {
		t.Fatalf("chat groups %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, cp.Handler(), "GET", "/v1/gateway/protocols/chat/config", "cp-token")
	var chat gatewayclient.ConfigView
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &chat) != nil || chat.APIKey.Configured || chat.UpstreamBaseURL != "" || chat.Generation != 1 {
		t.Fatalf("unconfigured chat slot %d %s", rec.Code, rec.Body.String())
	}
	if rec = doReq(t, cp.Handler(), "GET", "/v1/gateway/protocols/other/config", "cp-token"); rec.Code != 400 {
		t.Fatalf("unknown protocol %d %s", rec.Code, rec.Body.String())
	}
	before = secretReads.Load()
	rec = doReq(t, cp.Handler(), "GET", "/v1/catalog/upstream-models", "cp-token")
	if rec.Code != 200 || rec.Body.String() != "{\"models\":[{\"id\":\"model-a\"}]}\n" || secretReads.Load() != before {
		t.Fatalf("current read %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, cp.Handler(), "GET", "/v1/catalog/upstream-models?alias=relay", "cp-token")
	if rec.Code != 200 || secretReads.Load() != before+1 {
		t.Fatalf("alias read %d %s", rec.Code, rec.Body.String())
	}
	// Full response matrices live with the gateway/client and CP error classifier.
	// Here prove representative failures cross the real wire with distinct codes.
	rec = doReq(t, cp.Handler(), "GET", "/v1/catalog/upstream-models?alias=missing", "cp-token")
	if rec.Code != 404 || decodeError(t, rec).Error.Code != "UPSTREAM_ALIAS_NOT_FOUND" {
		t.Fatalf("missing alias %d %s", rec.Code, rec.Body.String())
	}
	upstreamStatus.Store(401)
	rec = doReq(t, cp.Handler(), "GET", "/v1/catalog/upstream-models", "cp-token")
	if rec.Code != 502 || decodeError(t, rec).Error.Code != "UPSTREAM_AUTH_FAILED" {
		t.Fatalf("upstream auth %d %s", rec.Code, rec.Body.String())
	}
	upstreamStatus.Store(200)
	for _, status := range []int32{404, 403} {
		secretStatus.Store(status)
		for _, path := range []string{"/v1/gateway/upstreams", "/v1/catalog/upstream-models?alias=relay"} {
			rec = doReq(t, cp.Handler(), "GET", path, "cp-token")
			want := "INTERNAL"
			if status == 404 {
				want = "UPSTREAM_NOT_CONFIGURED"
			}
			if rec.Code != 503 || decodeError(t, rec).Error.Code != want {
				t.Fatalf("Secret %d => %d %s", status, rec.Code, rec.Body.String())
			}
		}
	}
	secretStatus.Store(200)
	// Management auth does not become a caller 401 or an upstream credential error.
	badClient, _ := gatewayclient.NewHTTPClient(admin.URL, "wrong-admin-token", admin.Client())
	cp.gateway = badClient
	for _, path := range []string{"/v1/gateway/upstreams", "/v1/catalog/upstream-models"} {
		rec = doReq(t, cp.Handler(), "GET", path, "cp-token")
		if rec.Code != 502 || decodeError(t, rec).Error.Code != "INTERNAL" {
			t.Fatalf("admin auth %d %s", rec.Code, rec.Body.String())
		}
	}
	// Exercise an actual old-style whitelist miss with the real AdminPlane error
	// writer. Rewriting only these new paths models the previous route whitelist.
	handler := gateway.NewAdminPlane(store, gateway.AdminOptions{Exec: gateway.NewExecAuth(nil)}).Handler()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := r.Clone(r.Context())
		u := *r.URL
		u.Path = "/admin/unsupported-read"
		clone.URL = &u
		handler.ServeHTTP(w, clone)
	}))
	oldClient, err := gatewayclient.NewHTTPClient(old.URL, "synthetic-admin-token", old.Client())
	if err != nil {
		t.Fatal(err)
	}
	cp.gateway = oldClient
	for _, path := range []string{"/v1/gateway/upstreams", "/v1/catalog/upstream-models"} {
		rec = doReq(t, cp.Handler(), "GET", path, "cp-token")
		if rec.Code != 502 || decodeError(t, rec).Error.Code != "GATEWAY_CAPABILITY_UNSUPPORTED" {
			t.Fatalf("old whitelist %d %s", rec.Code, rec.Body.String())
		}
	}
	old.Close()
	// New CP against an old gateway that still serves /admin/config but not the
	// protocol endpoints: the CP fails explicitly; a fallback to the responses slot
	// would reach the Secret PATCH (counted below) or return a write error code.
	preProtocol := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/protocols/") {
			r = r.Clone(r.Context())
			r.URL.Path = "/admin/unsupported-read"
		}
		handler.ServeHTTP(w, r)
	}))
	defer preProtocol.Close()
	if cp.gateway, err = gatewayclient.NewHTTPClient(preProtocol.URL, "synthetic-admin-token", preProtocol.Client()); err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct{ method, path, body string }{
		{"GET", "/v1/gateway/protocols/chat/config", ""},
		{"GET", "/v1/gateway/protocols/responses/config", ""},
		{"PUT", "/v1/gateway/protocols/chat/config", `{"apiKey":"synthetic-chat-key"}`},
		{"PUT", "/v1/gateway/protocols/responses/config", `{"apiKey":"synthetic-responses-key"}`},
		{"POST", "/v1/gateway/protocols/responses/upstreams/relay/activate", ""},
	} {
		rec = doBodyReq(t, cp.Handler(), req.method, req.path, "cp-token", req.body)
		if rec.Code != 503 || decodeError(t, rec).Error.Code != "GATEWAY_CAPABILITY_UNSUPPORTED" {
			t.Fatalf("old gateway %s %s => %d %s", req.method, req.path, rec.Code, rec.Body.String())
		}
	}
	rec = doReq(t, cp.Handler(), "GET", "/v1/gateway/protocols/chat/upstreams", "cp-token")
	if rec.Code != 502 || decodeError(t, rec).Error.Code != "GATEWAY_CAPABILITY_UNSUPPORTED" {
		t.Fatalf("old gateway protocol upstreams => %d %s", rec.Code, rec.Body.String())
	}
	if store.Load().Generation != 1 {
		t.Fatalf("responses slot republished: generation=%d", store.Load().Generation)
	}
	if patches.Load() != 0 || strings.Contains(logs.String(), key) {
		t.Fatalf("mutation/leak: patches=%d logs=%s", patches.Load(), logs.String())
	}
}
func TestReadContractsDeclareActualDTOsAndErrors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]struct {
			Get struct {
				OperationID string         `json:"operationId"`
				Responses   map[string]any `json:"responses"`
			} `json:"get"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
			Responses map[string]any `json:"responses"`
		} `json:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/upstreams", "/admin/upstream-models"} {
		op := spec.Paths[path].Get
		if op.OperationID == "" || op.Responses["200"] == nil || op.Responses["401"] == nil || op.Responses["503"] == nil || op.Responses["504"] == nil {
			t.Fatalf("missing GET responses %s", path)
		}
	}
	if spec.Components.Responses["UpstreamReadError"] == nil {
		t.Fatal("invalid response ref")
	}
	for _, name := range []string{"UpstreamsView", "UpstreamModelList", "UpstreamGroupView"} {
		shape := spec.Components.Schemas[name]
		if len(shape.Required) == 0 || shape.Properties["apiKey"] != nil {
			t.Fatalf("invalid DTO %s", name)
		}
	}
	if !strings.Contains(string(raw), "upstream_config_timeout") || !strings.Contains(string(raw), "not_found") {
		t.Fatal("error matrix missing")
	}
	// Existing CP enum test reads and checks openapi/openapi.yaml directly too.
}
func TestGatewayReadDependencyTimeoutThroughCP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	c, _ := gatewayclient.NewHTTPClient(srv.URL, "token", srv.Client())
	cp := newTestServer(t, "cp-token")
	cp.gateway = c
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest("GET", "/v1/catalog/upstream-models", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer cp-token")
	rec := httptest.NewRecorder()
	cp.Handler().ServeHTTP(rec, req)
	if rec.Code != 504 || decodeError(t, rec).Error.Code != "INTERNAL" {
		t.Fatalf("CP dependency timeout %d %s", rec.Code, rec.Body.String())
	}
}
