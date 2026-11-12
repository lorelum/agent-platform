package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestLarkCreationBindingHTTPAndIdempotency(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	service := connections.NewLark(store, k8stest.NewGitHubFixture(t).LarkSecrets, nil)
	server.SetLarkService(service)
	server.creator.SetLarkService(service)
	a, err := service.Save(ctx, "", connections.LarkWrite{Name: "A", AppID: "cli_httpA", Brand: "feishu", AppSecret: "synthetic-http-a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := service.Save(ctx, "", connections.LarkWrite{Name: "B", AppID: "cli_httpB", Brand: "feishu", AppSecret: "synthetic-http-b"})
	if err != nil {
		t.Fatal(err)
	}
	create := func(configID string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"name":"fixed-lark","agents":["codex"],"githubConfigId":"github-000000000001","catalogProfileId":"prof-creation","larkConfigId":%q}`, configID)
		req := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "fixed-lark")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}
	accepted := create(a.ID)
	if accepted.Code != http.StatusAccepted {
		t.Fatal(accepted.Code, accepted.Body.String())
	}
	if replay := create(a.ID); replay.Code != http.StatusAccepted {
		t.Fatal("identical create did not replay", replay.Code, replay.Body.String())
	}
	if changed := create(b.ID); changed.Code != http.StatusConflict {
		t.Fatal("Lark selection was excluded from create request identity", changed.Code, changed.Body.String())
	}
	listed := doReq(t, server.Handler(), http.MethodGet, "/v1/lark-configs", "test-token")
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), "synthetic-http-") {
		t.Fatal("configuration response exposed credentials", listed.Code)
	}
}

func TestLarkCreationAdmissionLeavesNoPartialWorker(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	service := connections.NewLark(store, k8stest.NewGitHubFixture(t).LarkSecrets, nil)
	server.SetLarkService(service)
	server.creator.SetLarkService(service)
	pending := connections.LarkConfig{ID: "lark-000000000002", Name: "pending", AppID: "cli_httpPending", Brand: "feishu"}
	if err := store.SaveLarkConfig(ctx, pending); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, configID string
		status         int
	}{
		{"unknown", "lark-missing", http.StatusNotFound},
		{"missing-secret", pending.ID, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":%q,"agents":["codex"],"githubConfigId":"github-000000000001","catalogProfileId":"prof-creation","larkConfigId":%q}`, tc.name, tc.configID)
			req := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", tc.name)
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatal(rec.Code, rec.Body.String())
			}
			if _, err := store.GetContainerByIdempotencyKey(ctx, tc.name); !errors.Is(err, apperr.ErrNotFound) {
				t.Fatal("rejected binding persisted a worker", err)
			}
		})
	}
	rec := doBodyReq(t, server.Handler(), http.MethodPost, "/v1/containers", "test-token", `{"name":"without-lark","agents":["codex"],"githubConfigId":"github-000000000001","catalogProfileId":"prof-creation"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("unconfigured Lark rejected creation: %d %s", rec.Code, rec.Body.String())
	}
	var accepted struct {
		ID string `json:"containerId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatal(err)
	}
	if selection, err := store.ContainerLarkConfig(ctx, accepted.ID); err != nil || selection != "" {
		t.Fatal("unconfigured creation acquired an application", selection, err)
	}
}

type larkHTTPRuntime struct{}

func (larkHTTPRuntime) Call(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
	if p, ok := params.(map[string]any); method == "lark/status" && ok && p["revision"] == nil {
		return json.RawMessage(`{"supported":true,"busy":false}`), nil
	}
	return nil, errors.New("runtime disconnected before adoption readback")
}

func TestLarkInjectionHTTPDistinguishesMissingSelectionFromRemoval(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	service := connections.NewLark(store, k8stest.NewGitHubFixture(t).LarkSecrets, larkHTTPRuntime{})
	service.SetEnvironment(controlplane.ContentFacts{Environment: server.lifecycle})
	server.SetLarkService(service)
	app, err := service.Save(ctx, "", connections.LarkWrite{Name: "HTTP", AppID: "cli_httpRemove", Brand: "feishu", AppSecret: "synthetic-http-remove"})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := store.GetResidentCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := environment.CreationRefs("ctr-lark-http", candidate, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	worker := environment.Container{ID: "ctr-lark-http", Name: "lark-http", Framework: "codex", Status: "running", K8sRefsJSON: string(raw)}
	if err := store.RegisterEnvironment(ctx, &worker); err != nil {
		t.Fatal(err)
	}
	if err := store.SetContainerLarkConfig(ctx, worker.ID, app.ID); err != nil {
		t.Fatal(err)
	}
	path := "/v1/containers/" + worker.ID + "/lark"
	missing := doBodyReq(t, server.Handler(), http.MethodPut, path, "test-token", `{}`)
	if missing.Code != http.StatusBadRequest {
		t.Fatal("missing configId was accepted", missing.Code, missing.Body.String())
	}
	if selected, err := store.ContainerLarkConfig(ctx, worker.ID); err != nil || selected != app.ID {
		t.Fatal("missing configId detached worker", selected, err)
	}
	removed := doBodyReq(t, server.Handler(), http.MethodPut, path, "test-token", `{"configId":""}`)
	var result connections.LarkDelivery
	if removed.Code != http.StatusOK || json.Unmarshal(removed.Body.Bytes(), &result) != nil || result.ConfigID != "" || result.Delivery != "unknown" || result.Adoption != "unknown" {
		t.Fatal("removal falsely confirmed adoption", removed.Code, removed.Body.String())
	}
	if selected, err := store.ContainerLarkConfig(ctx, worker.ID); err != nil || selected != "" {
		t.Fatal("explicit removal was not accepted", selected, err)
	}
}
