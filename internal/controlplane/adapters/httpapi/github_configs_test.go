package httpapi

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"net/http"
	"strings"
	"testing"
	"time"

	githubadapter "github.com/lorelum/agent-platform/internal/controlplane/adapters/github"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

type waitingGitHubLogin struct{ ready chan struct{} }

func (l waitingGitHubLogin) Login(ctx context.Context, publish func(connections.DeviceCode)) (string, error) {
	publish(connections.DeviceCode{UserCode: "ABCD-1234", VerificationURI: "https://github.com/login/device"})
	close(l.ready)
	<-ctx.Done()
	return "", ctx.Err()
}

func TestGitHubAuthorizationHTTPBoundary(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	secrets := k8stest.NewGitHubFixture(t).Secrets
	service := connections.New(store, secrets, githubadapter.NewAccountChecker())
	ready := make(chan struct{})
	if err := service.EnableAuthorization(context.Background(), waitingGitHubLogin{ready}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	s.github = service
	id := "00000000-0000-0000-0000-000000000001"
	path := "/v1/github-authorizations/" + id
	for _, body := range []string{`{"name":"new","pat":"synthetic-browser-input"}`, `{"name":"new","configId":"another"}`} {
		rec := doBodyReq(t, s.Handler(), "PUT", path, "test-token", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatal("obsolete/ambiguous field accepted", rec.Code)
		}
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", path, "", `{"name":"new"}`); rec.Code != http.StatusUnauthorized {
		t.Fatal("unauthenticated login admitted")
	}
	rec := doBodyReq(t, s.Handler(), "PUT", path, "test-token", `{"name":"new"}`)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("authorization did not start")
	}
	rec = doReq(t, s.Handler(), "GET", path, "test-token")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("challenge response not protected", rec.Code)
	}
	var a connections.Authorization
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if a.State != "waiting" || a.UserCode != "ABCD-1234" || a.VerificationURI != "https://github.com/login/device" {
		t.Fatal("challenge unavailable", a)
	}
	if strings.Contains(rec.Body.String(), "device_code") || strings.Contains(rec.Body.String(), "token") {
		t.Fatal("private native fields exposed", rec.Body.String())
	}
	if err := secrets.WriteGitHubToken(context.Background(), a.ConfigID, []byte("synthetic-server-only")); err != nil {
		t.Fatal(err)
	}
	listed := doReq(t, s.Handler(), "GET", "/v1/github-configs", "test-token")
	if listed.Code != http.StatusOK || strings.Contains(listed.Body.String(), "synthetic-server-only") {
		t.Fatal("stored credential exposed", listed.Body.String())
	}
	cancelled := doReq(t, s.Handler(), "DELETE", path, "test-token")
	if cancelled.Code != http.StatusOK {
		t.Fatal(cancelled.Code, cancelled.Body.String())
	}
	if err := json.Unmarshal(cancelled.Body.Bytes(), &a); err != nil || a.State != "cancelled" {
		t.Fatal("cancel response misrepresented state", a, err)
	}
}

func TestEnvironmentOverviewReportsStoredGitHubCredentialsWithoutExposingThem(t *testing.T) {
	ctx := context.Background()
	server := newTestServer(t, "test-token")
	store := fixtureStore(server)
	admin, err := server.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	setHTTPTestCreator(server, newHTTPTestCreator(store, nil, nil, nil, server.cfg, server.logger))
	fixture := seedHTTPAdmission(t, server)
	for _, selected := range []string{"github-000000000001", ""} {
		id := "ctr-authorized"
		if selected == "" {
			id = "ctr-historical"
		}
		input := &usecase.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex"}, ResidentAgents: []string{"codex"}, GitHubConfigID: selected}
		if _, _, err := store.CreateContainerIdempotent(ctx, input, id, id, 0); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) ContainerDetailView {
		t.Helper()
		response := doReq(t, server.Handler(), http.MethodGet, "/v1/containers/"+id, "test-token")
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "synthetic-creation-credential") {
			t.Fatalf("detail response: %d %s", response.Code, response.Body.String())
		}
		var detail ContainerDetailView
		if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		return detail
	}
	if detail := read("ctr-authorized"); detail.GitHub == nil || detail.GitHub.ID != "github-000000000001" || detail.GitHub.Login != "fixture" || detail.GitHub.AccountID != 123 || !detail.GitHub.CredentialAvailable {
		t.Fatalf("stored authorization missing: %+v", detail.GitHub)
	}
	if detail := read("ctr-historical"); detail.GitHub != nil {
		t.Fatalf("historical authorization invented: %+v", detail.GitHub)
	}
	if err := fixture.Secrets.DeleteGitHubToken(ctx, "github-000000000001"); err != nil {
		t.Fatal(err)
	}
	if detail := read("ctr-authorized"); detail.GitHub == nil || detail.GitHub.ID != "github-000000000001" || detail.GitHub.Login != "fixture" || detail.GitHub.CredentialAvailable {
		t.Fatalf("missing credential lost association or claimed availability: %+v", detail.GitHub)
	}
}
