package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sigs.k8s.io/yaml"
	"strings"
	"sync"
	"testing"
)

// Read the contract itself, not a second hand-maintained set of allowed codes.
// OnceValues caches both the immutable enum and a possible read/parse failure.
var loadAPIErrorCodes = sync.OnceValues(func() (map[string]struct{}, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "http", "control-plane.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read CP OpenAPI: %w", err)
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse CP OpenAPI: %w", err)
	}
	enum := document.Components.Schemas["Error"].Properties["code"].Enum
	if len(enum) == 0 {
		return nil, errors.New("CP OpenAPI Error.code enum is missing or empty")
	}
	codes := make(map[string]struct{}, len(enum))
	for _, code := range enum {
		if strings.TrimSpace(code) == "" {
			return nil, errors.New("CP OpenAPI Error.code enum contains an empty code")
		}
		if _, exists := codes[code]; exists {
			return nil, fmt.Errorf("CP OpenAPI Error.code enum duplicates %q", code)
		}
		codes[code] = struct{}{}
	}
	return codes, nil
})

func assertAPIErrorContract(t *testing.T, rec *httptest.ResponseRecorder, body testErrorEnvelope) {
	t.Helper()
	codes, err := loadAPIErrorCodes()
	if err != nil {
		t.Fatal(err)
	}
	if _, declared := codes[body.Error.Code]; !declared {
		t.Fatalf("actual HTTP error code %q is not declared in OpenAPI Error.code enum; body=%s", body.Error.Code, rec.Body.String())
	}
	mediaType, _, err := mime.ParseMediaType(rec.Header().Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		t.Fatalf("error Content-Type=%q, want application/json", rec.Header().Get("Content-Type"))
	}
	if rec.Code < 400 || rec.Code > 599 || body.Error.Status != rec.Code || strings.TrimSpace(body.Error.Message) == "" {
		t.Fatalf("invalid error envelope=%+v HTTP status=%d", body.Error, rec.Code)
	}
	if body.Error.TraceID == "" || body.Error.TraceID != rec.Header().Get("X-Trace-ID") {
		t.Fatalf("error traceId=%q X-Trace-ID=%q", body.Error.TraceID, rec.Header().Get("X-Trace-ID"))
	}
}

func TestRetiredAPIErrorCodes(t *testing.T) {
	codes, err := loadAPIErrorCodes()
	if err != nil {
		t.Fatal(err)
	}
	// These retired coordination errors have no current producer.
	for _, code := range []string{"TOKEN_ROTATING", "SESSION_BUSY"} {
		if _, declared := codes[code]; declared {
			t.Errorf("retired code %q remains in CP OpenAPI", code)
		}
	}
}

func TestMappedAPIErrorContract(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		// Invalid stored native specs previously propagated environment.ErrInvalidSpec
		// through the default INTERNAL mapping; moving ownership is not an API change.
		{"native invalid spec", fmt.Errorf("catalog profile: %w", codex.ErrInvalidSpec), 500, "INTERNAL", "internal server error"},
		{"operator unavailable", environment.ErrOperatorUnavailable, 503, "INTERNAL", "Kubernetes integration is unavailable"},
		{"unsupported framework", environment.ErrUnsupportedFramework, 422, "MODEL_UNAVAILABLE", "framework is unavailable"},
		{"container limit", apperr.ErrLimit, 409, "CONFLICT", "container limit reached"},
		{"runtime unavailable", environment.ErrRuntimeUnavailable, 503, "INTERNAL", "runtime integration is unavailable"},
		{"container state", environment.ErrInvalidState, 409, "INVALID_STATE", "container state rejects operation"},
		{"upstream alias", &gatewayclient.Error{Status: 404, Code: "upstream_alias_not_found"}, 404, "UPSTREAM_ALIAS_NOT_FOUND", "preset upstream alias is not configured"},
		{"upstream unconfigured", &gatewayclient.Error{Status: 503, Code: "upstream_not_configured"}, 503, "UPSTREAM_NOT_CONFIGURED", "gateway upstream credentials are not configured"},
		{"upstream auth", &gatewayclient.Error{Status: 502, Code: "upstream_auth_failed"}, 502, "UPSTREAM_AUTH_FAILED", "upstream rejected the configured credentials"},
		{"upstream unsupported", &gatewayclient.Error{Status: 502, Code: "upstream_endpoint_unsupported"}, 502, "UPSTREAM_ENDPOINT_UNSUPPORTED", "upstream does not expose /v1/models"},
		{"upstream timeout", &gatewayclient.Error{Status: 504, Code: "upstream_timeout"}, 504, "UPSTREAM_TIMEOUT", "upstream models request timed out"},
		{"upstream unreachable", &gatewayclient.Error{Status: 502, Code: "upstream_unreachable"}, 502, "UPSTREAM_UNREACHABLE", "upstream models request failed"},
		{"gateway unconfigured", &gatewayclient.Error{Status: 503, Err: gatewayclient.ErrNotConfigured}, 503, "INTERNAL", "gateway integration is not configured"},
		{"gateway invalid", &gatewayclient.Error{Status: 400}, 400, "INVALID_ARGUMENT", "invalid gateway request"},
		{"gateway alias", &gatewayclient.Error{Status: 404}, 404, "UPSTREAM_ALIAS_NOT_FOUND", "preset upstream alias is not configured"},
		{"gateway conflict", &gatewayclient.Error{Status: 409}, 409, "CONFLICT", "gateway reports a conflicting preset upstream group"},
		{"gateway conflict detail", &gatewayclient.Error{Status: 409, Detail: "alias already exists"}, 409, "CONFLICT", "gateway reports a conflicting preset upstream group: alias already exists"},
		{"gateway timeout", &gatewayclient.Error{Status: 504}, 504, "INTERNAL", "gateway request timed out"},
		{"gateway unavailable", &gatewayclient.Error{Status: 503}, 503, "INTERNAL", "gateway unavailable"},
		{"gateway auth", &gatewayclient.Error{Status: 401}, 502, "INTERNAL", "gateway request failed"},
		{"gateway other", &gatewayclient.Error{Status: 502}, 502, "INTERNAL", "gateway request failed"},
		{"storage missing", apperr.ErrNotFound, 404, "NOT_FOUND", "resource not found"},
		{"storage conflict", apperr.ErrConflict, 409, "CONFLICT", "resource conflict"},
		{"name conflict", apperr.ErrNameConflict, 409, "CONFLICT", "当前范围内已存在同名资源，请更换名称。"},
		{"referenced resource", apperr.ErrReferenced, 409, "CONFLICT", "资源仍被引用，请先解除引用，再重试。"},
		{"stale revision", apperr.ErrRevisionConflict, 409, "CONFLICT", "资源版本已过期，请读取最新版本，核对修改后重新提交。"},
		{"storage invalid", apperr.ErrInvalid, 422, "CONFIG_INVALID", "configuration is invalid"},
		{"unknown", errors.New("private internal failure"), 500, "INTERNAL", "internal server error"},
	}
	for _, tc := range tests {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrapped=%t", tc.name, wrapped), func(t *testing.T) {
				err := tc.err
				if wrapped {
					err = fmt.Errorf("operation failed: %w", err)
				}
				rec := httptest.NewRecorder()
				writeMappedAPIError(rec, err)
				body := decodeError(t, rec)
				if rec.Code != tc.status || body.Error.Code != tc.code || body.Error.Message != tc.message {
					t.Fatalf("HTTP status=%d error=%+v, want %d %s %q", rec.Code, body.Error, tc.status, tc.code, tc.message)
				}
			})
		}
	}
}

// Exercise routing, handler and classification together. In particular, the
// purge code is a direct emission that never passes through classifyAPIError.
func TestHTTPHandlerErrorContract(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		path     string
		upstream error
		status   int
		code     string
	}{
		{"alias", http.MethodGet, "/v1/catalog/upstream-models?alias=missing", &gatewayclient.Error{Status: 404, Code: "upstream_alias_not_found"}, 404, "UPSTREAM_ALIAS_NOT_FOUND"},
		{"unconfigured", http.MethodGet, "/v1/catalog/upstream-models", &gatewayclient.Error{Status: 503, Code: "upstream_not_configured"}, 503, "UPSTREAM_NOT_CONFIGURED"},
		{"auth", http.MethodGet, "/v1/catalog/upstream-models", &gatewayclient.Error{Status: 502, Code: "upstream_auth_failed"}, 502, "UPSTREAM_AUTH_FAILED"},
		{"unsupported", http.MethodGet, "/v1/catalog/upstream-models", &gatewayclient.Error{Status: 502, Code: "upstream_endpoint_unsupported"}, 502, "UPSTREAM_ENDPOINT_UNSUPPORTED"},
		{"timeout", http.MethodGet, "/v1/catalog/upstream-models", &gatewayclient.Error{Status: 504, Code: "upstream_timeout"}, 504, "UPSTREAM_TIMEOUT"},
		{"unreachable", http.MethodGet, "/v1/catalog/upstream-models", &gatewayclient.Error{Status: 502, Code: "upstream_unreachable"}, 502, "UPSTREAM_UNREACHABLE"},
		{"purge confirmation mismatch", http.MethodDelete, "/v1/containers/ctr-contract?confirm=other", nil, 400, "INVALID_ARGUMENT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, "test-token")
			s.gateway = &fakeGatewayClient{err: tc.upstream}
			if tc.method == http.MethodDelete {
				if err := createHTTPFixtureContainer(fixtureStore(s), context.Background(), &environment.Container{ID: "ctr-contract", Name: "confirmation-target", Framework: "codex", Status: "released"}); err != nil {
					t.Fatal(err)
				}
			}
			rec := doReq(t, s.Handler(), tc.method, tc.path, "test-token")
			body := decodeError(t, rec)
			if rec.Code != tc.status || body.Error.Code != tc.code {
				t.Fatalf("HTTP status=%d error=%+v, want %d %s", rec.Code, body.Error, tc.status, tc.code)
			}
		})
	}
}
