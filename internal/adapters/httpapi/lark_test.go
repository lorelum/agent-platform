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

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLarkCreationBindingHTTPAndIdempotency(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	operator, err := k8s.NewClientWithClientset(fake.NewClientset(), "agents")
	if err != nil {
		t.Fatal(err)
	}
	service := connections.NewLark(store, k8s.NewLarkSecrets(operator), nil)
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
	var response struct {
		ID string `json:"containerId"`
	}
	if err = json.Unmarshal(accepted.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	overview := doReq(t, server.Handler(), http.MethodGet, "/v1/containers/"+response.ID, "test-token")
	var detail ContainerDetailView
	if overview.Code != http.StatusOK || json.Unmarshal(overview.Body.Bytes(), &detail) != nil || detail.Lark == nil || detail.Lark.ID != a.ID || detail.Lark.Name != a.Name || detail.Lark.AppID != a.AppID || strings.Contains(overview.Body.String(), "synthetic-http-") {
		t.Fatal("overview did not report the fixed application safely", overview.Code, overview.Body.String())
	}
	if replay := create(a.ID); replay.Code != http.StatusAccepted {
		t.Fatal("identical create did not replay", replay.Code, replay.Body.String())
	}
	if changed := create(b.ID); changed.Code != http.StatusConflict {
		t.Fatal("Lark selection was excluded from create request identity", changed.Code, changed.Body.String())
	}
	path := "/v1/containers/" + response.ID + "/lark"
	if rec := doBodyReq(t, server.Handler(), http.MethodPut, path, "test-token", fmt.Sprintf(`{"configId":%q,"revision":0,"maintenance":true}`, b.ID)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatal("retired selection API still accepted requests", rec.Code, rec.Body.String())
	}
	if selected, err := store.ContainerLarkConfig(ctx, response.ID); err != nil || selected != a.ID {
		t.Fatal("worker binding changed", selected, err)
	}
	if rec := doBodyReq(t, server.Handler(), http.MethodPut, path, "test-token", `{"configId":"","revision":0,"maintenance":true}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatal("retired disconnect API still accepted requests", rec.Code, rec.Body.String())
	}
	listed := doReq(t, server.Handler(), http.MethodGet, "/v1/lark-configs", "test-token")
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), "synthetic-http-") {
		t.Fatal("configuration response exposed credentials", listed.Code)
	}
}

func TestLarkCreationAdmissionLeavesNoPartialWorker(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	operator, err := k8s.NewClientWithClientset(fake.NewClientset(), "agents")
	if err != nil {
		t.Fatal(err)
	}
	service := connections.NewLark(store, k8s.NewLarkSecrets(operator), nil)
	server.SetLarkService(service)
	server.creator.SetLarkService(service)
	pending := connections.LarkConfig{ID: "lark-000000000002", Name: "pending", AppID: "cli_httpPending", Brand: "feishu"}
	if err = store.SaveLarkConfig(ctx, pending); err != nil {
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
}
