package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

func TestPublicHTTPAuthenticatedReleaseAndManagementCopyOwnership(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	s.publicLibrary = store
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	author := createSessionFixtureUser(t, s, ctx, "public-author")
	authorCookie := authenticatedFixtureCookie(t, s, author)
	adminCookie := authenticatedFixtureCookie(t, s, admin)
	authorCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: author.ID, OwnerID: author.ID})
	source, err := store.SaveInstruction(authorCtx, instructions.Instruction{ID: "author-instruction", Name: "Shared", Agent: "codex", Content: "fixed original"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := serveSession(s, "GET", "/v1/public-resources", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous public library: %d %s", rec.Code, rec.Body.String())
	}
	publish := usecase.PublishResource{Kind: "instruction", SourceID: source.ID, Revision: source.Revision}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources", authorCookie, publish); rec.Code != http.StatusForbidden {
		t.Fatalf("member publish: %d %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("POST", "/v1/public-resources", strings.NewReader(`{"kind":"instruction","sourceId":"author-instruction","revision":1}`))
	req.AddCookie(adminCookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-AP-Context", "management")
	rejected := httptest.NewRecorder()
	s.Handler().ServeHTTP(rejected, req)
	if rejected.Code != http.StatusNotFound {
		t.Fatalf("admin published a member's private source: %d %s", rejected.Code, rejected.Body.String())
	}
	adminCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	adminSource, err := store.SaveInstruction(adminCtx, instructions.Instruction{ID: "admin-instruction", Name: "Shared", Agent: "codex", Content: "fixed original"})
	if err != nil {
		t.Fatal(err)
	}
	publish.SourceID, publish.Revision = adminSource.ID, adminSource.Revision
	published := accountRequestTest(s, "POST", "/v1/public-resources", adminCookie, publish)
	if published.Code != http.StatusCreated {
		t.Fatalf("publish: %d %s", published.Code, published.Body.String())
	}
	var v usecase.PublicVersion
	if err = json.Unmarshal(published.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	worker := &environment.Container{ID: "public-worker", Name: "public-worker", Framework: "codex", Status: "running", OwnerUserID: admin.ID}
	if err := store.RegisterEnvironment(ctx, worker); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []struct {
		path  string
		limit int
	}{
		{"/v1/public-resources", 32 << 10},
		{"/v1/public-resources/" + v.ID + "/withdraw", 4096},
		{"/v1/public-resources/" + v.ID + "/copy", mcpprojection.MaxBytes},
		{"/v1/containers/" + worker.ID + "/public-resources/" + v.ID + "/preview", mcpprojection.MaxBytes},
		{"/v1/containers/" + worker.ID + "/public-resources/" + v.ID + "/apply", mcpprojection.MaxBytes},
		{"/v1/public-copies/instruction/" + adminSource.ID, mcpprojection.MaxBytes},
	} {
		t.Run(endpoint.path, func(t *testing.T) {
			for _, tc := range []struct {
				name, body string
				stream     bool
			}{
				{"malformed", "{", false},
				{"unknown field", `{"unknown":1}`, false},
				{"multiple documents", "{} {}", false},
				{"known length over limit", "{}" + strings.Repeat(" ", endpoint.limit), false},
				{"unknown length over limit", "{}" + strings.Repeat(" ", endpoint.limit), true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(tc.body))
					if tc.stream {
						req.ContentLength = -1
					}
					req.AddCookie(adminCookie)
					req.Header.Set("Origin", "http://example.com")
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					s.Handler().ServeHTTP(rec, req)
					body := decodeError(t, rec)
					assertAPIErrorContract(t, rec, body)
					if rec.Code != http.StatusBadRequest || body.Error.Code != "INVALID_ARGUMENT" {
						t.Fatalf("%d %s", rec.Code, rec.Body)
					}
				})
			}
		})
	}
	if rec := serveSession(s, "GET", "/v1/public-resources/"+v.ID, authorCookie, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fixed original") {
		t.Fatalf("authenticated public read: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+adminSource.ID, authorCookie, ""); rec.Code != http.StatusNotFound {
		t.Fatal("public release opened private author source")
	}
	req = httptest.NewRequest("POST", "/v1/public-resources/"+v.ID+"/copy", strings.NewReader(`{"name":"My independent copy"}`))
	req.AddCookie(adminCookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("X-AP-Context", "management")
	copied := httptest.NewRecorder()
	s.Handler().ServeHTTP(copied, req)
	if copied.Code != http.StatusCreated {
		t.Fatalf("management copy: %d %s", copied.Code, copied.Body.String())
	}
	var copy struct {
		ID string `json:"id"`
	}
	if err = json.Unmarshal(copied.Body.Bytes(), &copy); err != nil {
		t.Fatal(err)
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("copy did not belong to actor personal view: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, authorCookie, ""); rec.Code != http.StatusNotFound {
		t.Fatal("copy belonged to original author")
	}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources", adminCookie, publish); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "PUBLIC_RESOURCE_UNCHANGED") {
		t.Fatalf("unchanged publication: %d %s", rec.Code, rec.Body.String())
	}
	legacy, err := store.PublishResource(authorCtx, usecase.PublishResource{Kind: "instruction", SourceID: source.ID, Revision: source.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources/"+legacy.ID+"/withdraw", authorCookie, struct{}{}); rec.Code != http.StatusForbidden {
		t.Fatalf("legacy author withdrew publication: %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{legacy.ID, v.ID} {
		if rec := accountRequestTest(s, "POST", "/v1/public-resources/"+id+"/withdraw", adminCookie, struct{}{}); rec.Code != http.StatusNoContent {
			t.Fatalf("admin withdraw: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := accountRequestTest(s, "POST", "/v1/public-resources/"+v.ID+"/copy", adminCookie, map[string]string{"name": "Rejected"}); rec.Code != http.StatusConflict {
		t.Fatalf("withdrawn version copied: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, "GET", "/v1/instructions/"+copy.ID, adminCookie, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fixed original") {
		t.Fatal("withdrawal revoked or changed independent copy")
	}
}

func TestPublicMCPCopyUpdateKeepsAcceptedWorkerSnapshot(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	secrets := k8stest.NewMCPSecrets(t)
	service := mcp.New(store, secrets, nil, nil)
	s.mcp = service
	s.publicLibrary = store
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	member := createSessionFixtureUser(t, s, ctx, "mcp-consumer")
	cookie := authenticatedFixtureCookie(t, s, member)
	owner := func(id string) context.Context {
		return accounts.WithAccess(ctx, accounts.Access{ActorID: id, OwnerID: id})
	}
	adminCtx, memberCtx := owner(admin.ID), owner(member.ID)
	const header = "Authorization"
	authorValue, oldValue, newValue := rand.Text(), rand.Text(), rand.Text()
	source, err := service.Save(adminCtx, mcpprojection.Source{Name: "Shared MCP", Transport: "http", Enabled: true, URL: "https://example.invalid/old", Headers: map[string]string{header: authorValue}})
	if err != nil {
		t.Fatal(err)
	}
	publish := func(source mcpprojection.Source) usecase.PublicVersion {
		t.Helper()
		v, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "mcp", SourceID: source.ID, Revision: source.Revision})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v1 := publish(source)
	binding := func(value string) mcp.Binding { return mcp.Binding{Headers: map[string]string{header: value}} }
	rec := accountRequestTest(s, "POST", "/v1/public-resources/"+v1.ID+"/copy", cookie, map[string]any{"name": "My MCP", "binding": binding(oldValue)})
	var copy struct {
		ID string `json:"id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &copy) != nil || copy.ID == "" {
		t.Fatalf("copy failed: status=%d", rec.Code)
	}
	before, err := store.GetMCPSource(memberCtx, copy.ID)
	if err != nil {
		t.Fatal(err)
	}
	worker := &environment.Container{ID: "copy-worker", Name: "copy-worker", Framework: "codex", Status: "running", OwnerUserID: member.ID, K8sRefsJSON: `{"combination":{"mcpVersion":"1"}}`}
	if err := store.RegisterEnvironment(ctx, worker); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptMCP(memberCtx, worker.ID, mcp.State{
		Snapshot:  mcpprojection.Snapshot{Agents: map[string][]mcpprojection.Source{"codex": {before}}},
		Operation: mcp.Operation{ID: "existing", Status: "completed"},
	}, worker.DesiredRevision); err != nil {
		t.Fatal(err)
	}
	accepted, err := store.GetMCPState(memberCtx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	source.URL = "https://example.invalid/new"
	source, err = service.Save(adminCtx, source)
	if err != nil {
		t.Fatal(err)
	}
	v2 := publish(source)
	ordinary, err := service.Save(memberCtx, mcpprojection.Source{Name: "Ordinary MCP", Transport: "http", URL: "https://example.invalid/ordinary"})
	if err != nil {
		t.Fatal(err)
	}
	listed := serveSession(s, "GET", "/v1/mcp-sources", cookie, "")
	var result struct {
		Items []struct {
			ID         string
			PublicCopy bool
		}
	}
	if listed.Code != http.StatusOK || json.Unmarshal(listed.Body.Bytes(), &result) != nil || len(result.Items) != 2 {
		t.Fatalf("owner list: %d %s", listed.Code, listed.Body)
	}
	marks := map[string]bool{}
	for _, item := range result.Items {
		marks[item.ID] = item.PublicCopy
	}
	if !marks[copy.ID] || marks[ordinary.ID] || marks[source.ID] || strings.Contains(listed.Body.String(), v1.ID) {
		t.Fatalf("incorrect copy projection: %s", listed.Body)
	}
	for _, invalid := range []map[string]any{
		{"revision": before.Revision, "versionId": v2.ID},
		{"revision": before.Revision, "confirmed": true},
		{"versionId": v2.ID, "confirmed": true},
	} {
		rec := accountRequestTest(s, "POST", "/v1/public-copies/mcp/"+copy.ID, cookie, invalid)
		body := decodeError(t, rec)
		if rec.Code != 422 || body.Error.Code != "CONFIG_INVALID" {
			t.Fatalf("invalid copy acceptance: %d %s", rec.Code, rec.Body)
		}
	}
	if unchanged, err := store.GetMCPSource(memberCtx, copy.ID); err != nil || !reflect.DeepEqual(unchanged, before) {
		t.Fatal("invalid copy acceptance changed the copy")
	}
	rec = accountRequestTest(s, "POST", "/v1/public-copies/mcp/"+copy.ID, cookie, map[string]any{
		"revision": before.Revision, "versionId": v2.ID, "confirmed": true, "binding": binding(newValue),
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("update failed: status=%d", rec.Code)
	}
	saved, err := store.GetMCPSource(memberCtx, copy.ID)
	if err != nil || saved.ID != copy.ID || saved.Name != before.Name || saved.URL != source.URL || saved.Revision != before.Revision+1 || saved.Headers[header] != mcp.Mask {
		t.Fatal("update did not preserve copy identity and save a masked new definition")
	}
	raw, err := secrets.ReadMCPSecret(memberCtx, copy.ID, false, saved.SecretDigest)
	var exact mcpprojection.Source
	if err != nil || json.Unmarshal(raw, &exact) != nil || exact.Headers[header] != newValue {
		t.Fatal("updated private Secret does not contain the consumer binding")
	}
	after, err := store.GetMCPState(memberCtx, worker.ID)
	if err != nil || !reflect.DeepEqual(after, accepted) {
		t.Fatal("updating the copy changed the worker's accepted state")
	}
}
