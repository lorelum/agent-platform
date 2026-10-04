package http

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/storage"
	"sigs.k8s.io/yaml"
)

func TestFrameworkImageCRUDAndAuth(t *testing.T) {
	s := newTestServer(t, "test-token")
	path := "/v1/framework-images"
	for _, method := range []string{"GET", "POST"} {
		rec := doReq(t, s.Handler(), method, path, "")
		if rec.Code != http.StatusUnauthorized || decodeError(t, rec).Error.Code != "UNAUTHORIZED" {
			t.Fatalf("%s anonymous: %d %s", method, rec.Code, rec.Body.String())
		}
	}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		rec := doReq(t, s.Handler(), method, path+"/pi", "")
		if rec.Code != http.StatusUnauthorized || decodeError(t, rec).Error.Code != "UNAUTHORIZED" {
			t.Fatalf("%s anonymous: %d %s", method, rec.Code, rec.Body.String())
		}
	}
	rec := doBodyReq(t, s.Handler(), "POST", path, "test-token", `{"framework":"pi","repository":"ghcr.io/example/pi-worker","tag":"baseline-v2.15"}`)
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != path+"/pi" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created frameworkImageView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Framework != "pi" || created.Repository != "ghcr.io/example/pi-worker" || created.Tag != "baseline-v2.15" || created.UpdatedAt == "" {
		t.Fatalf("created: %+v", created)
	}
	rec = doBodyReq(t, s.Handler(), "POST", path, "test-token", `{"framework":"pi","repository":"ghcr.io/example/pi-worker","tag":"baseline-v2.15"}`)
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("duplicate: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "GET", path+"/pi", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"updatedAt"`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "GET", path, "test-token")
	var listed struct {
		Items []frameworkImageView `json:"items"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Items) != 2 || listed.Items[0].Framework != "codex" || listed.Items[1].Framework != "pi" {
		t.Fatalf("list sorting: %+v", listed.Items)
	}
	rec = doBodyReq(t, s.Handler(), "PUT", path+"/pi", "test-token", `{"repository":"ghcr.io/example/pi-next","tag":"baseline-v2.16"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var updated frameworkImageView
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Framework != "pi" || updated.Repository != "ghcr.io/example/pi-next" || updated.Tag != "baseline-v2.16" || updated.UpdatedAt == "" {
		t.Fatalf("updated: %+v", updated)
	}
	rec = doReq(t, s.Handler(), "DELETE", path+"/codex", "test-token")
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("default deletion: %d %s", rec.Code, rec.Body.String())
	}
	if err := s.store.CreateContainer(context.Background(), &storage.Container{ID: "pi1", Name: "pi1", Framework: "pi"}); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), "DELETE", path+"/pi", "test-token")
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("referenced deletion: %d %s", rec.Code, rec.Body.String())
	}
	// Same-value PUT is a no-op: expected state is not a heartbeat.
	rec = doBodyReq(t, s.Handler(), "PUT", path+"/pi", "test-token", `{"repository":"ghcr.io/example/pi-next","tag":"baseline-v2.16"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-value update: %d %s", rec.Code, rec.Body.String())
	}
	var unchanged frameworkImageView
	if err := json.Unmarshal(rec.Body.Bytes(), &unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged.UpdatedAt != updated.UpdatedAt {
		t.Fatalf("same-value update refreshed timestamp: %+v -> %+v", updated, unchanged)
	}

	// An unreferenced non-default mapping can be removed.
	rec = doBodyReq(t, s.Handler(), "POST", path, "test-token", `{"framework":"opencode","repository":"ghcr.io/example/opencode-worker","tag":"baseline-v2.15"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create opencode: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "DELETE", path+"/opencode", "test-token")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
}

func TestFrameworkImageErrorsAndEmptyList(t *testing.T) {
	// A fresh production-style DB has no seeded release image.
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := newServer(&config.Config{APIToken: "test-token"}, db, nil, nil, nil)
	rec := doReq(t, s.Handler(), "GET", "/v1/framework-images", "test-token")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
		t.Fatalf("empty list: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"GET", "/v1/framework-images/pi", "", 404, "NOT_FOUND"},
		{"PUT", "/v1/framework-images/pi", `{"repository":"ghcr.io/example/pi","tag":"baseline-v2.15"}`, 404, "NOT_FOUND"},
		{"DELETE", "/v1/framework-images/pi", "", 404, "NOT_FOUND"},
		{"POST", "/v1/framework-images", `{"repository":"ghcr.io/example/pi","tag":"baseline-v2.15"}`, 400, "INVALID_ARGUMENT"},
		{"POST", "/v1/framework-images", `{"framework":"pi","repository":"ghcr.io/example/pi","tag":"latest"}`, 400, "INVALID_ARGUMENT"},
		{"PUT", "/v1/framework-images/pi", `{"tag":"baseline-v2.15"}`, 400, "INVALID_ARGUMENT"},
		{"POST", "/v1/framework-images", `{"framework":"pi","repository":"ghcr.io/example/pi","tag":"baseline-v2.15","extra":true}`, 400, "INVALID_ARGUMENT"},
		{"PATCH", "/v1/framework-images", "", 405, "INVALID_ARGUMENT"},
	} {
		rec = doBodyReq(t, s.Handler(), tc.method, tc.path, "test-token", tc.body)
		if rec.Code != tc.status || decodeError(t, rec).Error.Code != tc.code {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	// The HTTP creation route exposes a missing mapping as MODEL_UNAVAILABLE,
	// without silently selecting a codex image from an env/default value.
	s.creator = lifecycle.NewCreator(db, &httpFakeOperator{}, httpFakeWaiter{}, &httpFakeRegistrar{}, &config.Config{MaxContainers: 10}, nil)
	rec = doBodyReq(t, s.Handler(), "POST", "/v1/containers", "test-token", `{"name":"worker","framework":"codex"}`)
	if rec.Code != 422 || decodeError(t, rec).Error.Code != "MODEL_UNAVAILABLE" {
		t.Fatalf("unmapped codex: %d %s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "POST", "/v1/containers", "test-token", `{"name":"worker"}`)
	if rec.Code != 422 || decodeError(t, rec).Error.Code != "MODEL_UNAVAILABLE" {
		t.Fatalf("missing framework must not default: %d %s", rec.Code, rec.Body.String())
	}
	explicitHash, err := hashCreateRequest(createContainerRequest{Name: "worker", Framework: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	missingHash, err := hashCreateRequest(createContainerRequest{Name: "worker"})
	if err != nil || explicitHash == missingHash {
		t.Fatalf("framework remains part of idempotency hash: explicit=%s missing=%s err=%v", explicitHash, missingHash, err)
	}
	status, code, _ := classifyAPIError(storage.ErrFrameworkImageUnavailable)
	if status != 422 || code != "MODEL_UNAVAILABLE" {
		t.Fatalf("missing mapping: %d %s", status, code)
	}
}

func TestFrameworkImageOpenAPIContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for path, methods := range map[string][]string{"/v1/framework-images": {"get", "post"}, "/v1/framework-images/{framework}": {"get", "put", "delete"}} {
		for _, method := range methods {
			if doc.Paths[path][method] == nil {
				t.Errorf("OpenAPI missing %s %s", method, path)
			}
		}
	}
	for schema, required := range map[string][]string{"FrameworkImage": {"framework", "repository", "tag", "updatedAt"}, "FrameworkImageCreateRequest": {"framework", "repository", "tag"}, "FrameworkImageUpdateRequest": {"repository", "tag"}, "FrameworkImageList": {"items"}} {
		if got := doc.Components.Schemas[schema].Required; !reflect.DeepEqual(got, required) {
			t.Errorf("%s required=%v want %v", schema, got, required)
		}
	}
}

func TestCorruptStoredFrameworkImageIsInternalNotClientError(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "corrupt-image.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE framework_images SET tag='latest'`); err != nil {
		t.Fatal(err)
	}
	server := newServer(&config.Config{APIToken: "test-token"}, store, nil, nil, nil)
	for _, path := range []string{"/v1/framework-images", "/v1/framework-images/codex"} {
		rec := doReq(t, server.Handler(), "GET", path, "test-token")
		apiError := decodeError(t, rec)
		if rec.Code != 500 || apiError.Error.Code != "INTERNAL" || rec.Header().Get("X-Trace-ID") != apiError.Error.TraceID {
			t.Fatalf("corrupt image misclassified: %d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "latest") {
			t.Fatal("stored configuration detail leaked")
		}
	}
}
