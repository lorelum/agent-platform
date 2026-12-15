package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

func fixtureRefs(agents ...string) string {
	combination := environment.ResidentCombination{
		Base:   environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline"},
		Agents: make(map[string]environment.ResidentImage, len(agents)),
	}
	for _, agent := range agents {
		combination.Agents[agent] = environment.ResidentImage{Repository: "ghcr.io/example/" + agent, Tag: "baseline"}
	}
	raw, _ := json.Marshal(environment.K8sRefs{Combination: &combination})
	return string(raw)
}

func seedFilterContainers(t *testing.T, s *Server) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []environment.Container{
		{ID: "c1", Name: "alpha-one", Framework: "omp", K8sRefsJSON: fixtureRefs("codex")},
		{ID: "c2", Name: "beta-two", Framework: "omp", K8sRefsJSON: fixtureRefs("codex", "omp")},
		{ID: "c3", Name: "alpha-three", Framework: "omp", K8sRefsJSON: fixtureRefs("omp")},
	} {
		if err := createHTTPFixtureContainer(fixtureStore(s), ctx, &c); err != nil {
			t.Fatalf("seed %s: %v", c.ID, err)
		}
	}
	if err := fixtureStore(s).SetContainerFailure(ctx, "c3", environment.FailureReasonProvisionFailed); err != nil {
		t.Fatal(err)
	}
}

type decodedContainerList struct {
	Items         []ContainerView `json:"items"`
	NextPageToken string          `json:"next_page_token"`
}

func listContainers(t *testing.T, s *Server, path string) decodedContainerList {
	t.Helper()
	rec := doReq(t, s.Handler(), http.MethodGet, path, "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("list %s = %d %s", path, rec.Code, rec.Body.String())
	}
	var page decodedContainerList
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestContainerListFiltersAndPagination(t *testing.T) {
	s := newTestServer(t, "test-token")
	seedFilterContainers(t, s)

	if got := listContainers(t, s, "/v1/containers?q=ALPHA"); len(got.Items) != 2 || got.Items[0].ID != "c1" || got.Items[1].ID != "c3" {
		t.Fatalf("q filter=%+v", got)
	}
	if got := listContainers(t, s, "/v1/containers?agent=omp"); len(got.Items) != 2 || got.Items[0].ID != "c2" || got.Items[1].ID != "c3" {
		t.Fatalf("agent filter=%+v", got)
	}
	if got := listContainers(t, s, "/v1/containers?status=failed"); len(got.Items) != 1 || got.Items[0].ID != "c3" {
		t.Fatalf("status filter=%+v", got)
	}
	if got := listContainers(t, s, "/v1/containers?q=alpha&agent=omp"); len(got.Items) != 1 || got.Items[0].ID != "c3" {
		t.Fatalf("combined filter=%+v", got)
	}
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers?status=bogus", "test-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d", rec.Code)
	}

	first := listContainers(t, s, "/v1/containers?q=alpha&page_size=1")
	if len(first.Items) != 1 || first.Items[0].ID != "c1" || first.NextPageToken == "" {
		t.Fatalf("first filtered page=%+v", first)
	}
	second := listContainers(t, s, "/v1/containers?q=alpha&page_size=1&page_token="+first.NextPageToken)
	if len(second.Items) != 1 || second.Items[0].ID != "c3" || second.NextPageToken != "" {
		t.Fatalf("second filtered page=%+v", second)
	}
}

func TestContainerListAgentsAndRuntimeAreFactual(t *testing.T) {
	s := newTestServer(t, "test-token")
	seedFilterContainers(t, s)
	s.runtimeSnap = func(containerID string) (workerops.Snapshot, bool) {
		if containerID != "c2" {
			return workerops.Snapshot{}, false
		}
		return workerops.Snapshot{State: workerops.StateHealthy, Transport: "tcp"}, true
	}

	page := listContainers(t, s, "/v1/containers?q=beta")
	if len(page.Items) != 1 {
		t.Fatalf("items=%+v", page.Items)
	}
	item := page.Items[0]
	if len(item.Agents) != 2 || item.Agents[0] != "codex" || item.Agents[1] != "omp" {
		t.Fatalf("agents=%+v", item.Agents)
	}
	if item.Runtime == nil || item.Runtime.State != workerops.StateHealthy {
		t.Fatalf("runtime=%+v", item.Runtime)
	}
	if got := listContainers(t, s, "/v1/containers?q=one"); len(got.Items) != 1 || got.Items[0].Runtime != nil {
		t.Fatalf("unregistered row should omit runtime: %+v", got.Items)
	}
}

func TestContainerDetailPaseoURLOnlyWhenExposed(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	if err := createHTTPFixtureContainer(fixtureStore(s), ctx, &environment.Container{
		ID: "ctr-0123456789ab", Name: "exposed", Framework: "omp", K8sRefsJSON: fixtureRefs("codex"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := createHTTPFixtureContainer(fixtureStore(s), ctx, &environment.Container{
		ID: "ctr-legacy", Name: "legacy", Framework: "omp", K8sRefsJSON: fixtureRefs("codex"),
	}); err != nil {
		t.Fatal(err)
	}
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-0123456789ab", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	} else {
		var detail ContainerDetailView
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.PaseoURL != "" {
			t.Fatalf("exposure disabled should omit paseoUrl: %q", detail.PaseoURL)
		}
	}

	s.cfg.PaseoExposureEnabled = true
	s.cfg.PaseoDomainSuffix = "agent.internal.example"
	rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-0123456789ab", "test-token")
	var detail ContainerDetailView
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.PaseoURL != "https://ctr-0123456789ab.agent.internal.example" {
		t.Fatalf("paseoUrl=%q", detail.PaseoURL)
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-legacy", "test-token")
	detail = ContainerDetailView{}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.PaseoURL != "" {
		t.Fatalf("legacy id should omit paseoUrl: %q", detail.PaseoURL)
	}
}

func TestContainerOwnerUsernameInSelfAndAdminViews(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	alice := createSessionFixtureUser(t, s, ctx, "alice-owner")
	aliceCookie := authenticatedFixtureCookie(t, s, alice)
	adminCookie := authenticatedFixtureCookie(t, s, admin)

	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-admin-own", Name: "admin-worker", Framework: "omp", Status: "running", OwnerUserID: admin.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-alice-own", Name: "alice-worker", Framework: "omp", Status: "running", OwnerUserID: alice.ID}); err != nil {
		t.Fatal(err)
	}

	// Self-owned list & detail for member.
	rec := serveSession(s, http.MethodGet, "/v1/containers", aliceCookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("alice list = %d %s", rec.Code, rec.Body.String())
	}
	var selfList decodedContainerList
	if err := json.Unmarshal(rec.Body.Bytes(), &selfList); err != nil {
		t.Fatal(err)
	}
	if len(selfList.Items) != 1 || selfList.Items[0].ID != "ctr-alice-own" || selfList.Items[0].OwnerUsername != alice.Username {
		t.Fatalf("self list ownerUsername = %+v, want %q", selfList.Items, alice.Username)
	}
	rec = serveSession(s, http.MethodGet, "/v1/containers/ctr-alice-own", aliceCookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("alice detail = %d %s", rec.Code, rec.Body.String())
	}
	var selfDetail ContainerDetailView
	if err := json.Unmarshal(rec.Body.Bytes(), &selfDetail); err != nil {
		t.Fatal(err)
	}
	if selfDetail.OwnerUsername != alice.Username {
		t.Fatalf("self detail ownerUsername = %q, want %q", selfDetail.OwnerUsername, alice.Username)
	}

	// Admin management list & detail viewing another user's container.
	req := httptest.NewRequest(http.MethodGet, "/v1/containers", nil)
	req.AddCookie(adminCookie)
	req.Header.Set("X-AP-Context", "management")
	mgmtRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(mgmtRec, req)
	if mgmtRec.Code != http.StatusOK {
		t.Fatalf("admin mgmt list = %d %s", mgmtRec.Code, mgmtRec.Body.String())
	}
	var mgmtList decodedContainerList
	if err := json.Unmarshal(mgmtRec.Body.Bytes(), &mgmtList); err != nil {
		t.Fatal(err)
	}
	gotOwners := map[string]string{}
	for _, item := range mgmtList.Items {
		gotOwners[item.ID] = item.OwnerUsername
	}
	if gotOwners["ctr-admin-own"] != admin.Username || gotOwners["ctr-alice-own"] != alice.Username {
		t.Fatalf("admin mgmt list ownerUsernames = %+v, want admin=%q alice=%q", gotOwners, admin.Username, alice.Username)
	}

	detailReq := httptest.NewRequest(http.MethodGet, "/v1/containers/ctr-alice-own", nil)
	detailReq.AddCookie(adminCookie)
	detailReq.Header.Set("X-AP-Context", "management")
	detailRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("admin mgmt detail = %d %s", detailRec.Code, detailRec.Body.String())
	}
	var mgmtDetail ContainerDetailView
	if err := json.Unmarshal(detailRec.Body.Bytes(), &mgmtDetail); err != nil {
		t.Fatal(err)
	}
	if mgmtDetail.OwnerUsername != alice.Username {
		t.Fatalf("admin mgmt detail ownerUsername = %q, want %q", mgmtDetail.OwnerUsername, alice.Username)
	}
}

type failingListAccountsStore struct {
	accounts.Store
	err error
}

func (f failingListAccountsStore) ListAccounts(context.Context) ([]accounts.User, error) {
	return nil, f.err
}

func TestContainerOwnerUsernameLookupFailureReturnsError(t *testing.T) {
	cases := []struct {
		name       string
		listErr    error
		wantStatus int
		wantCode   string
	}{
		{name: "storage error", listErr: errors.New("accounts storage failed"), wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL"},
		{name: "forbidden", listErr: accounts.ErrForbidden, wantStatus: http.StatusForbidden, wantCode: "FORBIDDEN"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, "test-token")
			store := fixtureStore(s)
			ctx := context.Background()
			admin, err := s.accounts.Administrator(ctx)
			if err != nil {
				t.Fatal(err)
			}
			alice := createSessionFixtureUser(t, s, ctx, "alice-owner")
			adminCookie := authenticatedFixtureCookie(t, s, admin)

			if err := store.RegisterEnvironment(ctx, &environment.Container{
				ID: "ctr-alice-own", Name: "alice-worker", Framework: "omp", Status: "running", OwnerUserID: alice.ID,
			}); err != nil {
				t.Fatal(err)
			}

			failingAccounts, err := accounts.NewWithMinCostForTest(failingListAccountsStore{Store: store, err: tc.listErr})
			if err != nil {
				t.Fatal(err)
			}
			s.accounts = failingAccounts

			for _, path := range []string{"/v1/containers", "/v1/containers/ctr-alice-own"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.AddCookie(adminCookie)
				req.Header.Set("X-AP-Context", "management")
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("GET %s = %d %s, want %d", path, rec.Code, rec.Body.String(), tc.wantStatus)
				}
				if gotCode := decodeError(t, rec).Error.Code; gotCode != tc.wantCode {
					t.Fatalf("GET %s error code = %q, want %q", path, gotCode, tc.wantCode)
				}
			}
		})
	}
}
