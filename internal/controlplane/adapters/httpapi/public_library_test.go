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
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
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
			ID               string                    `json:"id"`
			CopyOf           string                    `json:"copyOf"`
			PublicCopy       bool                      `json:"publicCopy"`
			PublicCopyStatus *usecase.PublicCopyStatus `json:"publicCopyStatus"`
		}
	}
	if listed.Code != http.StatusOK || json.Unmarshal(listed.Body.Bytes(), &result) != nil || len(result.Items) != 2 {
		t.Fatalf("owner list: %d %s", listed.Code, listed.Body)
	}
	marks := map[string]bool{}
	statuses := map[string]*usecase.PublicCopyStatus{}
	for _, item := range result.Items {
		if item.CopyOf != "" {
			t.Fatalf("top-level copyOf should not be projected on Source: %s", listed.Body)
		}
		marks[item.ID] = item.PublicCopy
		statuses[item.ID] = item.PublicCopyStatus
	}
	wantStatus := usecase.PublicCopyStatus{
		CopyOf:          v1.ID,
		AppliedVersion:  1,
		UpdateAvailable: true,
		LatestVersionID: v2.ID,
		LatestVersion:   2,
	}
	if !marks[copy.ID] || marks[ordinary.ID] || marks[source.ID] || statuses[ordinary.ID] != nil || statuses[copy.ID] == nil || *statuses[copy.ID] != wantStatus {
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

type countingPublicLibrary struct {
	usecase.PublicLibrary
	listStatusCalls int
	checkCalls      int
}

func (c *countingPublicLibrary) ListPublicCopyStatuses(ctx context.Context, kind string) (map[string]usecase.PublicCopyStatus, error) {
	c.listStatusCalls++
	return c.PublicLibrary.ListPublicCopyStatuses(ctx, kind)
}

func (c *countingPublicLibrary) CheckPublicCopy(ctx context.Context, kind, id string) (usecase.PublicCopy, error) {
	c.checkCalls++
	return c.PublicLibrary.CheckPublicCopy(ctx, kind, id)
}

func TestListEndpointsInlinePublicCopyStatus(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	counter := &countingPublicLibrary{PublicLibrary: store}
	s.publicLibrary = counter

	secrets := k8stest.NewMCPSecrets(t)
	mcpSvc := mcp.New(store, secrets, nil, nil)
	s.mcp = mcpSvc

	pluginSvc := plugins.New(nil, nil)
	pluginSvc.ConfigureLibrary(store, nil)
	s.plugins = pluginSvc

	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	member := createSessionFixtureUser(t, s, ctx, "list-copy-member")
	memberCookie := authenticatedFixtureCookie(t, s, member)
	adminCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	memberCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: member.ID, OwnerID: member.ID})

	// 1. Skill: v1 copied by member, then v2 published by admin; member also has a private non-copy skill.
	skillFiles1, _ := json.Marshal([]skills.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("# v1")}})
	adminSkill := skills.Skill{ID: "admin-skill", Name: "Shared Skill", Directory: "shared-skill", Source: json.RawMessage(`{"kind":"upload"}`), Digest: skills.Hash(skillFiles1), Content: skillFiles1}
	if _, err := store.SaveSkills(adminCtx, []skills.Skill{adminSkill}); err != nil {
		t.Fatal(err)
	}
	pubSkillV1, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "skill", SourceID: adminSkill.ID, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	copiedSkillID, err := store.CopyPublicVersion(memberCtx, pubSkillV1.ID, "Copied Skill")
	if err != nil {
		t.Fatal(err)
	}
	skillFiles2, _ := json.Marshal([]skills.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("# v2")}})
	adminSkill.Revision = 1
	adminSkill.Content = skillFiles2
	adminSkill.Digest = skills.Hash(skillFiles2)
	if _, err := store.SaveSkills(adminCtx, []skills.Skill{adminSkill}); err != nil {
		t.Fatal(err)
	}
	pubSkillV2, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "skill", SourceID: adminSkill.ID, Revision: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSkills(memberCtx, []skills.Skill{{ID: "member-skill", Name: "Own Skill", Directory: "own-skill", Source: json.RawMessage(`{"kind":"upload"}`), Digest: skills.Hash(skillFiles1), Content: skillFiles1}}); err != nil {
		t.Fatal(err)
	}

	// 2. Instruction: v1 copied by member (up to date) + non-copy instruction.
	adminInst, err := store.SaveInstruction(adminCtx, instructions.Instruction{ID: "admin-inst", Name: "Shared Inst", Agent: "codex", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	pubInstV1, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "instruction", SourceID: adminInst.ID, Revision: adminInst.Revision})
	if err != nil {
		t.Fatal(err)
	}
	copiedInstID, err := store.CopyPublicVersion(memberCtx, pubInstV1.ID, "Copied Inst")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveInstruction(memberCtx, instructions.Instruction{ID: "member-inst", Name: "Own Inst", Agent: "codex", Content: "own"}); err != nil {
		t.Fatal(err)
	}

	// 3. Plugin: v1 copied by member, v2 published by admin + non-copy plugin source.
	adminPlugin, err := pluginSvc.AddSource(adminCtx, "omp", "npm:@ap/test-plugin@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	pubPluginV1, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "plugin", SourceID: adminPlugin.ID, Revision: adminPlugin.Revision, Plugin: "@ap/test-plugin"})
	if err != nil {
		t.Fatal(err)
	}
	copiedPluginID, err := store.CopyPublicVersion(memberCtx, pubPluginV1.ID, "Copied Plugin")
	if err != nil {
		t.Fatal(err)
	}
	adminPluginV2, err := pluginSvc.AddSource(adminCtx, "omp", "npm:@ap/test-plugin@2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	pubPluginV2, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "plugin", SourceID: adminPluginV2.ID, Revision: adminPluginV2.Revision, Plugin: "@ap/test-plugin"})
	if err != nil {
		t.Fatal(err)
	}
	ownPlugin, err := pluginSvc.AddSource(memberCtx, "omp", "npm:@ap/own-plugin@1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	// 4. MCP: v1 copied by member (up to date) + non-copy MCP source.
	adminMCP, err := mcpSvc.Save(adminCtx, mcpprojection.Source{Name: "Shared MCP", Transport: "http", Enabled: true, URL: "https://example.invalid/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	pubMCPV1, err := store.PublishResource(adminCtx, usecase.PublishResource{Kind: "mcp", SourceID: adminMCP.ID, Revision: adminMCP.Revision})
	if err != nil {
		t.Fatal(err)
	}
	copiedMCP, err := mcpSvc.Save(memberCtx, mcpprojection.Source{Name: "Copied MCP", Transport: "http", Enabled: true, URL: "https://example.invalid/mcp", CopyOf: pubMCPV1.ID})
	if err != nil {
		t.Fatal(err)
	}
	ownMCP, err := mcpSvc.Save(memberCtx, mcpprojection.Source{Name: "Own MCP", Transport: "http", Enabled: true, URL: "https://example.invalid/own"})
	if err != nil {
		t.Fatal(err)
	}

	decodeStatuses := func(path string) map[string]*usecase.PublicCopyStatus {
		t.Helper()
		rec := serveSession(s, "GET", path, memberCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		var payload struct {
			Items []struct {
				ID               string                    `json:"id"`
				PublicCopyStatus *usecase.PublicCopyStatus `json:"publicCopyStatus"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		out := make(map[string]*usecase.PublicCopyStatus, len(payload.Items))
		for _, item := range payload.Items {
			out[item.ID] = item.PublicCopyStatus
		}
		return out
	}

	skillStatuses := decodeStatuses("/v1/skills")
	wantSkill := usecase.PublicCopyStatus{CopyOf: pubSkillV1.ID, AppliedVersion: 1, UpdateAvailable: true, LatestVersionID: pubSkillV2.ID, LatestVersion: 2}
	if skillStatuses["member-skill"] != nil || skillStatuses[copiedSkillID] == nil || *skillStatuses[copiedSkillID] != wantSkill {
		t.Fatalf("skills statuses = %+v, want %+v", skillStatuses, wantSkill)
	}

	instStatuses := decodeStatuses("/v1/instructions")
	wantInst := usecase.PublicCopyStatus{CopyOf: pubInstV1.ID, AppliedVersion: 1, UpdateAvailable: false}
	if instStatuses["member-inst"] != nil || instStatuses[copiedInstID] == nil || *instStatuses[copiedInstID] != wantInst {
		t.Fatalf("instructions statuses = %+v, want %+v", instStatuses, wantInst)
	}

	pluginStatuses := decodeStatuses("/v1/plugin-sources?agent=omp")
	wantPlugin := usecase.PublicCopyStatus{CopyOf: pubPluginV1.ID, AppliedVersion: 1, UpdateAvailable: true, LatestVersionID: pubPluginV2.ID, LatestVersion: 2}
	if pluginStatuses[ownPlugin.ID] != nil || pluginStatuses[copiedPluginID] == nil || *pluginStatuses[copiedPluginID] != wantPlugin {
		t.Fatalf("plugin statuses = %+v, want %+v", pluginStatuses, wantPlugin)
	}

	mcpStatuses := decodeStatuses("/v1/mcp-sources")
	wantMCP := usecase.PublicCopyStatus{CopyOf: pubMCPV1.ID, AppliedVersion: 1, UpdateAvailable: false}
	if mcpStatuses[ownMCP.ID] != nil || mcpStatuses[copiedMCP.ID] == nil || *mcpStatuses[copiedMCP.ID] != wantMCP {
		t.Fatalf("mcp statuses = %+v, want %+v", mcpStatuses, wantMCP)
	}

	if counter.listStatusCalls != 4 || counter.checkCalls != 0 {
		t.Fatalf("expected 4 batch status calls and 0 per-item checks, got list=%d check=%d", counter.listStatusCalls, counter.checkCalls)
	}
}
