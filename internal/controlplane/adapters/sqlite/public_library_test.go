package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

func publicOwners(t *testing.T, s *Store) (context.Context, context.Context) {
	t.Helper()
	service, err := accounts.NewWithMinCostForTest(s)
	if err != nil {
		t.Fatal(err)
	}
	a, err := service.Initialize(context.Background(), "author", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	b, err := service.Create(context.Background(), a.ID, "consumer")
	if err != nil {
		t.Fatal(err)
	}
	return accounts.WithAccess(context.Background(), accounts.Access{ActorID: a.ID, OwnerID: a.ID}), accounts.WithAccess(context.Background(), accounts.Access{ActorID: b.User.ID, OwnerID: b.User.ID})
}

func TestPublicReleasePinsCompleteContentAndIndependentCopies(t *testing.T) {
	s := openTestStore(t)
	a, b := publicOwners(t, s)
	files := []skills.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("# Complete bundle")}, {Path: "scripts/helper.sh", Mode: 0755, Data: []byte("printf fixture")}}
	raw, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	authorSkill := skills.Skill{ID: "author-skill", Name: "Shared", Directory: "shared", Source: json.RawMessage(`{"kind":"upload"}`), Digest: skills.Hash(raw), Content: raw}
	if _, err := s.SaveSkills(a, []skills.Skill{authorSkill}); err != nil {
		t.Fatal(err)
	}
	authorInstruction := instructions.Instruction{ID: "author-instruction", Name: "Shared", Agent: "codex", Content: "original"}
	for range 5 {
		authorInstruction, err = s.SaveInstruction(a, authorInstruction)
		if err != nil {
			t.Fatal(err)
		}
	}
	library := plugins.New(nil, nil)
	library.ConfigureLibrary(s, nil)
	first, err := library.AddSource(a, "omp", "npm:@ap402/fixture@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	releases := map[string]usecase.PublicVersion{}
	for _, input := range []usecase.PublishResource{{Kind: "skill", SourceID: authorSkill.ID, Revision: 1}, {Kind: "instruction", SourceID: authorInstruction.ID, Revision: 5}, {Kind: "plugin", SourceID: first.ID, Revision: first.Revision, Plugin: "@ap402/fixture"}} {
		v, err := s.PublishResource(a, input)
		if err != nil {
			t.Fatal(err)
		}
		if v.Version != 1 || v.SourceRevision != input.Revision {
			t.Fatalf("private and public revisions conflated: %+v", v)
		}
		releases[input.Kind] = v
		if _, err := s.PublishResource(a, input); !errors.Is(err, usecase.ErrPublicResourceUnchanged) {
			t.Fatalf("unchanged %s publication: %v", input.Kind, err)
		}
	}
	if _, err := s.GetSkill(b, authorSkill.ID); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("public access relaxed private ownership: %v", err)
	}
	if _, err := s.PublishResource(b, usecase.PublishResource{Kind: "instruction", SourceID: authorInstruction.ID, Revision: 5}); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("consumer published author source: %v", err)
	}
	copies := map[string]string{}
	for kind, v := range releases {
		copies[kind], err = s.CopyPublicVersion(b, v.ID, "My copy")
		if err != nil {
			t.Fatal(err)
		}
	}
	authorInstruction.Content = "new private text"
	authorInstruction, err = s.SaveInstruction(a, authorInstruction)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: authorInstruction.ID, Revision: authorInstruction.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.ResourceID != releases["instruction"].ResourceID {
		t.Fatal("release lineage changed")
	}
	if _, err := s.CopyPublicVersion(b, releases["instruction"].ID, "Stale copy"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("replaced publication remained available for adoption: %v", err)
	}
	other := instructions.Instruction{ID: "other-instruction", Name: "Unrelated", Agent: "codex", Content: "unrelated"}
	other, err = s.SaveInstruction(a, other)
	if err != nil {
		t.Fatal(err)
	}
	otherRelease, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: other.ID, Revision: other.Revision})
	if err != nil {
		t.Fatal(err)
	}
	other, err = s.SaveInstruction(a, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: other.ID, Revision: other.Revision}); !errors.Is(err, usecase.ErrPublicResourceUnchanged) {
		t.Fatalf("private revision without public changes: %v", err)
	}
	if same, err := s.GetPublicVersion(a, otherRelease.ID); err != nil || !same.Current || same.PublishedAt != otherRelease.PublishedAt {
		t.Fatalf("unchanged publication altered the current release: %+v %v", same, err)
	}
	listed, err := s.ListPublicVersions(b, "instruction")
	if err != nil || len(listed) != 2 {
		t.Fatalf("library must contain only the current publication of each resource: %+v %v", listed, err)
	}
	for _, v := range listed {
		if (v.ID != otherRelease.ID && v.ID != v2.ID) || !v.Current || v.Agent != "codex" || v.Instruction != nil {
			t.Fatalf("library exposed replaced content or lost current metadata: %+v", v)
		}
	}
	if err := s.WithdrawPublicVersion(a, v2.ID); err != nil {
		t.Fatal(err)
	}
	listed, err = s.ListPublicVersions(b, "instruction")
	if err != nil || len(listed) != 1 || listed[0].ResourceID == v2.ResourceID {
		t.Fatalf("withdrawing the current publication resurrected an old one: %+v %v", listed, err)
	}
	second, err := library.AddSource(a, "omp", "npm:@ap402/fixture@2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Revision != first.Revision+1 {
		t.Fatal("npm exact-spec edit lost private source identity")
	}
	oldPlugin, err := s.GetPluginSource(b, releases["plugin"].ID)
	if err != nil || !strings.Contains(string(oldPlugin.Plugins[0].Source), "1.0.0") {
		t.Fatalf("public npm target followed private edit: %+v %v", oldPlugin, err)
	}
	reopened, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: authorInstruction.ID, Revision: authorInstruction.Revision})
	if err != nil || reopened.ID == v2.ID || reopened.Version != 3 || reopened.ResourceID != v2.ResourceID {
		t.Fatalf("relisting must not reactivate the old publication ID: %+v %v", reopened, err)
	}
	copyID := copies["instruction"]
	state, err := s.CheckPublicCopy(b, "instruction", copyID)
	if err != nil || state.AppliedVersion != 1 || state.Update == nil || state.Update.ID != reopened.ID {
		t.Fatalf("private copy did not discover the current version in its own series: %+v %v", state, err)
	}
	if err := s.UpdatePublicCopy(a, "instruction", copyID, reopened.ID, state.Revision); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("author updated another owner's copy: %v", err)
	}
	if err := s.UpdatePublicCopy(b, "instruction", copyID, v2.ID, state.Revision); !errors.Is(err, apperr.ErrConfirmationExpired) {
		t.Fatalf("withdrawn version accepted: %v", err)
	}
	for kind, v := range releases {
		t.Run(kind, func(t *testing.T) {
			copyID := copies[kind]
			if kind != "instruction" {
				if err := s.WithdrawPublicVersion(a, v.ID); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "skill":
				copy, err := s.GetSkill(b, copyID)
				if err != nil {
					t.Fatal(err)
				}
				var got []skills.File
				if err = json.Unmarshal(copy.Content, &got); err != nil || !reflect.DeepEqual(got, files) {
					t.Fatalf("helper bytes or executable mode lost: %+v %v", got, err)
				}
				copy.Name = "Edited copy"
				if _, err = s.SaveSkills(b, []skills.Skill{copy}); err != nil {
					t.Fatal("withdrawal controlled private skill edit", err)
				}
				if _, err = s.SaveSkillTemplate(b, skills.SkillTemplate{ID: "own-template", Name: "Own", Members: []string{copyID}}, 0); err != nil {
					t.Fatal(err)
				}
				if _, err = skills.New(s).Resolve(b, "own-template"); err != nil {
					t.Fatal("withdrawal controlled private skill use", err)
				}
				authorSkill.Revision = 1
				files[1].Data = []byte("printf updated")
				authorSkill.Content, _ = json.Marshal(files)
				authorSkill.Digest = skills.Hash(authorSkill.Content)
				if _, err = s.SaveSkills(a, []skills.Skill{authorSkill}); err != nil {
					t.Fatal(err)
				}
				next, err := s.PublishResource(a, usecase.PublishResource{Kind: "skill", SourceID: authorSkill.ID, Revision: 2})
				if err != nil {
					t.Fatal(err)
				}
				if err = s.UpdatePublicCopy(b, "skill", copyID, next.ID, copy.Revision+1); err != nil {
					t.Fatal(err)
				}
				saved, err := s.GetSkill(b, copyID)
				if err != nil || saved.Name != copy.Name || json.Unmarshal(saved.Content, &got) != nil || !reflect.DeepEqual(got, files) {
					t.Fatalf("updated Skill lost the private name, file contents or permissions: %v", err)
				}
				if err = s.DeleteSkillTemplate(b, "own-template"); err != nil {
					t.Fatal(err)
				}
				if err = s.DeleteSkill(b, copyID); err != nil {
					t.Fatal(err)
				}
			case "instruction":
				copy, err := s.GetInstruction(b, copyID)
				if err != nil || copy.Content != "original" {
					t.Fatalf("copy followed private revision: %+v %v", copy, err)
				}
				copy.Content = "consumer edit"
				copy, err = s.SaveInstruction(b, copy)
				if err != nil {
					t.Fatal("withdrawal controlled private instruction edit", err)
				}
				if err := s.UpdatePublicCopy(b, "instruction", copyID, reopened.ID, state.Revision); !errors.Is(err, apperr.ErrConfirmationExpired) {
					t.Fatalf("confirmation overwrote a concurrent private edit: %v", err)
				}
				if err := s.UpdatePublicCopy(b, "instruction", copyID, reopened.ID, copy.Revision); err != nil {
					t.Fatal(err)
				}
				saved, err := s.GetInstruction(b, copyID)
				if err != nil || saved.Name != copy.Name || saved.Content != reopened.Instruction.Content || saved.Revision != copy.Revision+1 {
					t.Fatalf("private copy not updated in place: %+v %v", saved, err)
				}
				checked, err := s.CheckPublicCopy(b, "instruction", copyID)
				if err != nil || checked.AppliedVersion != reopened.Version || checked.Update != nil {
					t.Fatalf("copy lineage not advanced: %+v %v", checked, err)
				}
				if err = s.DeleteInstruction(b, copyID); err != nil {
					t.Fatal(err)
				}
			case "plugin":
				copy, err := s.GetPluginSource(b, copyID)
				if err != nil || !strings.Contains(string(copy.Plugins[0].Source), "1.0.0") {
					t.Fatalf("private plugin copy changed: %+v %v", copy, err)
				}
				updated, err := library.AddSource(b, "omp", "npm:@ap402/fixture@1.1.0")
				if err != nil || updated.ID == copyID {
					t.Fatalf("native registration replaced the independent copy: %+v %v", updated, err)
				}
				stillPinned, err := s.GetPluginSource(b, copyID)
				if err != nil || !reflect.DeepEqual(copy, stillPinned) {
					t.Fatalf("native registration modified copy: %+v %v", stillPinned, err)
				}
				next, err := s.PublishResource(a, usecase.PublishResource{Kind: "plugin", SourceID: second.ID, Revision: second.Revision, Plugin: "@ap402/fixture"})
				if err != nil {
					t.Fatal(err)
				}
				if err = s.UpdatePublicCopy(b, "plugin", copyID, next.ID, copy.Revision); err != nil {
					t.Fatal(err)
				}
				copy, err = s.GetPluginSource(b, copyID)
				if err != nil || !strings.Contains(string(copy.Plugins[0].Source), "2.0.0") {
					t.Fatalf("copied Plugin definition did not advance: %v", err)
				}
				if err = library.RemoveEntry(b, copyID, "@ap402/fixture", copy.Revision); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if _, err := s.CopyPublicVersion(b, releases["instruction"].ID, "Rejected"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("withdrawn source copied: %v", err)
	}
	pinned, err := s.GetPublicVersion(b, releases["instruction"].ID)
	if err != nil || pinned.Instruction.Content != "original" {
		t.Fatalf("withdrawal erased immutable content: %+v %v", pinned, err)
	}
}

func TestPublicMCPKeysOnlyAndRetainedAcceptance(t *testing.T) {
	s := openTestStore(t)
	a, b := publicOwners(t, s)
	authorDigest := rand.Text()
	source, err := s.SaveMCPSource(a, mcpprojection.Source{ID: "mcp-" + strings.Repeat("a", 24), Name: "Authenticated", Enabled: true, Transport: "http", URL: "https://example.invalid/mcp", Headers: map[string]string{"Authorization": mcp.Mask}, SecretDigest: authorDigest})
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.PublishResource(a, usecase.PublishResource{Kind: "mcp", SourceID: source.ID, Revision: source.Revision})
	if err != nil {
		t.Fatal(err)
	}
	published, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if v.MCP.Headers["Authorization"] != "" || v.MCP.SecretDigest != "" || strings.Contains(string(published), authorDigest) || strings.Contains(string(published), mcp.Mask) {
		t.Fatal("published author credential metadata or a usable mask")
	}
	source.SecretDigest = rand.Text()
	source, err = s.SaveMCPSource(a, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishResource(a, usecase.PublishResource{Kind: "mcp", SourceID: source.ID, Revision: source.Revision}); !errors.Is(err, usecase.ErrPublicResourceUnchanged) {
		t.Fatalf("rotating only the private credential changed the publication: %v", err)
	}
	listed, err := s.ListPublicVersions(b, "mcp")
	if err != nil || len(listed) != 1 || listed[0].Transport != "http" || listed[0].Enabled == nil || !*listed[0].Enabled || listed[0].MCP != nil {
		t.Fatalf("MCP list lost connection metadata or exposed the full definition: %+v %v", listed, err)
	}
	template, err := s.GetMCPSource(b, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range []mcp.Binding{{}, {Headers: map[string]string{"Authorization": mcp.Mask}}} {
		if _, err := mcp.BindPublic(template, binding); !errors.Is(err, apperr.ErrInvalid) {
			t.Fatalf("missing personal binding accepted: %v", err)
		}
	}
	bound, err := mcp.BindPublic(template, mcp.Binding{Headers: map[string]string{"Authorization": rand.Text()}})
	if err != nil {
		t.Fatal(err)
	}
	private := bound
	private.ID, private.Name, private.Revision, private.CopyOf = "mcp-"+strings.Repeat("b", 24), "Private MCP", 0, v.ID
	private.Headers = map[string]string{"Authorization": mcp.Mask}
	private, err = s.SaveMCPSource(b, private)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,k8s_refs_json) VALUES('consumer-worker','consumer-worker','codex','running',?,?)`, accounts.OwnerID(b), `{"combination":{"mcpVersion":"1"}}`); err != nil {
		t.Fatal(err)
	}
	accepted := mcp.State{Snapshot: mcpprojection.Snapshot{Agents: map[string][]mcpprojection.Source{"codex": {bound}}}, Operation: mcp.Operation{ID: "before-withdrawal", Status: "accepted"}}
	// Persist only a masked snapshot, just as the existing MCP service does.
	accepted.Snapshot.Agents["codex"][0].Headers["Authorization"] = mcp.Mask
	if err = s.AcceptMCP(b, "consumer-worker", accepted, 0); err != nil {
		t.Fatal(err)
	}
	source.URL = "https://example.invalid/replacement"
	source, err = s.SaveMCPSource(a, source)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := s.PublishResource(a, usecase.PublishResource{Kind: "mcp", SourceID: source.ID, Revision: source.Revision})
	if err != nil {
		t.Fatal(err)
	}
	check, err := s.CheckPublicCopy(b, "mcp", private.ID)
	if err != nil || check.Update == nil || check.Update.ID != replacement.ID || check.Update.MCP.Headers["Authorization"] != "" {
		t.Fatalf("MCP copy check exposed credentials or missed replacement: %v", err)
	}
	private.URL, private.CopyOf = replacement.MCP.URL, replacement.ID
	private, err = s.SaveMCPSource(b, private)
	if err != nil {
		t.Fatal(err)
	}
	check, err = s.CheckPublicCopy(b, "mcp", private.ID)
	if err != nil || check.AppliedVersion != replacement.Version || check.Update != nil {
		t.Fatalf("MCP copy lineage not advanced: %v", err)
	}
	savedCopy, err := s.GetMCPSource(b, private.ID)
	if err != nil || savedCopy.Name != "Private MCP" || savedCopy.URL != replacement.MCP.URL || savedCopy.Headers["Authorization"] != mcp.Mask {
		t.Fatalf("MCP copy update lost its identity or masked state: %v", err)
	}
	if _, err := s.GetMCPSource(b, v.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("replaced MCP remained available for new selection: %v", err)
	}
	if err = s.WithdrawPublicVersion(a, replacement.ID); err != nil {
		t.Fatal(err)
	}
	current, err := s.GetMCPState(b, "consumer-worker")
	if err != nil {
		t.Fatal(err)
	}
	current.Operation.ID = "unrelated-retained-apply"
	if err = s.AcceptMCP(b, "consumer-worker", current, 0); err != nil {
		t.Fatal("withdrawal blocked unchanged accepted definition", err)
	}
	current, err = s.GetMCPState(b, "consumer-worker")
	if err != nil || current.Snapshot.Agents["codex"][0].URL != bound.URL || current.Snapshot.Agents["codex"][0].ID != v.ID {
		t.Fatalf("publication replacement changed accepted worker content: %+v %v", current, err)
	}
	current.Snapshot.Agents["omp"] = current.Snapshot.Agents["codex"]
	if err = s.AcceptMCP(b, "consumer-worker", current, 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("withdrawn definition newly adopted for another agent: %v", err)
	}
	current, err = s.GetMCPState(b, "consumer-worker")
	if err != nil || len(current.Snapshot.Agents["omp"]) != 0 {
		t.Fatal("rejected adoption changed worker")
	}
}

func TestPublicSkillIsNotAnInjectionTemplate(t *testing.T) {
	s := openTestStore(t)
	a, b := publicOwners(t, s)
	data, err := json.Marshal([]skills.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("# Accepted")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SaveSkills(a, []skills.Skill{{ID: "source", Name: "Source", Directory: "source", Source: json.RawMessage(`{"kind":"upload"}`), Content: data, Digest: skills.Hash(data)}}); err != nil {
		t.Fatal(err)
	}
	v, err := s.PublishResource(a, usecase.PublishResource{Kind: "skill", SourceID: "source", Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = skills.New(s).Resolve(b, v.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("public skill resolved as a template: %v", err)
	}
}

func TestPublicPluginCopyKeepsExistingMarket(t *testing.T) {
	s := openTestStore(t)
	admin, member := publicOwners(t, s)
	probe := plugins.Entry{ID: "probe@native", Name: "probe"}
	other := plugins.Entry{ID: "other@native", Name: "other"}
	market := plugins.LibrarySource{ID: "admin-market", Agent: "codex", Kind: "git", Name: "native", URL: "https://github.com/example/catalog", Revision: 1, Plugins: []plugins.Entry{probe, other}}
	if _, err := s.SavePluginSource(admin, market); err != nil {
		t.Fatal(err)
	}
	memberMarket := market
	memberMarket.ID = "member-market"
	if _, err := s.SavePluginSource(member, memberMarket); err != nil {
		t.Fatal(err)
	}
	for _, entry := range market.Plugins {
		version, err := s.PublishResource(admin, usecase.PublishResource{Kind: "plugin", SourceID: market.ID, Revision: 1, Plugin: entry.Name})
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.CopyPublicVersion(member, version.ID, "Private copy")
		if err != nil {
			t.Fatal(err)
		}
		copied, err := s.GetPluginSource(member, id)
		if err != nil || id == memberMarket.ID || copied.URL != market.URL || !reflect.DeepEqual(copied.Plugins, []plugins.Entry{entry}) {
			t.Fatalf("copy changed native locator or entry identity: %+v %v", copied, err)
		}
	}
	saved, err := s.GetPluginSource(member, memberMarket.ID)
	if err != nil || !reflect.DeepEqual(saved, memberMarket) {
		t.Fatalf("copy modified the original private market: %+v %v", saved, err)
	}
}

func TestPublicPluginRejectsRuntimeChangeBeforeLock(t *testing.T) {
	s := openTestStore(t)
	ctx, _ := publicOwners(t, s)
	source, err := s.SavePluginSource(ctx, plugins.LibrarySource{
		ID: "plugin-source", Agent: "codex", Kind: "git", Name: "native",
		URL: "https://github.com/example/catalog", Revision: 1,
		Plugins: []plugins.Entry{{ID: "probe@native", Name: "probe", Source: json.RawMessage(`{"source":"local","path":"./probe"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	version, err := s.PublishResource(ctx, usecase.PublishResource{Kind: "plugin", SourceID: source.ID, Revision: source.Revision, Plugin: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status,owner_user_id) VALUES('plugin-worker','Plugin','codex','running',?)`, accounts.OwnerID(ctx)); err != nil {
		t.Fatal(err)
	}
	env := &pluginLibraryEnvironment{extendedInstall: true, beforeLock: func() error {
		_, err := s.db.ExecContext(ctx, `UPDATE containers SET desired_revision=desired_revision+1 WHERE id='plugin-worker'`)
		return err
	}}
	calls := 0
	service := plugins.New(pluginLibraryRuntime{call: func(context.Context, string, string, any) (json.RawMessage, error) {
		calls++
		return nil, errors.New("fixture transport unavailable")
	}}, env)
	service.ConfigureLibrary(s, nil)
	revision := int64(0)
	if _, err := service.Install(ctx, "plugin-worker", "codex", version.ID, "probe", true, &revision); !errors.Is(err, apperr.ErrConfirmationExpired) {
		t.Fatalf("runtime changed while waiting for lock: %v", err)
	}
	var versionID, result string
	const accepted = `SELECT version_id,result FROM container_public_plugins WHERE container_id=? AND agent=? AND plugin_id=?`
	readAccepted := func() error {
		return s.db.QueryRowContext(ctx, accepted, "plugin-worker", "codex", "probe@native").Scan(&versionID, &result)
	}
	if err = readAccepted(); !errors.Is(err, sql.ErrNoRows) || calls != 0 {
		t.Fatalf("stale confirmation accepted or dispatched: calls=%d err=%v", calls, err)
	}
	env.beforeLock = nil
	revision = 1
	if _, err := service.Install(ctx, "plugin-worker", "codex", version.ID, "probe", true, &revision); err != nil {
		t.Fatal(err)
	}
	if err = readAccepted(); err != nil || versionID != version.ID || calls != 1 {
		t.Fatalf("reconfirmed operation not accepted exactly once: version=%s calls=%d err=%v", versionID, calls, err)
	}
	originalResult := result
	env.extendedInstall = false
	npm, err := service.AddSource(ctx, "omp", "npm:@ap402/fixture@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Install(ctx, "plugin-worker", "omp", npm.ID, "@ap402/fixture", true, nil); !errors.Is(err, plugins.ErrRuntimeUpdateRequired) {
		t.Fatalf("legacy npm install: %v", err)
	}
	if _, err := service.Install(ctx, "plugin-worker", "codex", version.ID, "probe", true, &revision); !errors.Is(err, plugins.ErrRuntimeUpdateRequired) {
		t.Fatalf("legacy public replacement: %v", err)
	}
	if err = readAccepted(); err != nil || versionID != version.ID || result != originalResult || calls != 1 {
		t.Fatalf("unsupported operation reached acceptance or runtime: version=%s calls=%d err=%v", versionID, calls, err)
	}
	native := plugins.New(pluginLibraryRuntime{call: func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
		switch method {
		case "plugins/list":
			return json.RawMessage(`{"agent":"codex","scope":"user","sources":[],"plugins":[{"id":"probe@native"}],"hooks":[],"hookDiscovery":"succeeded"}`), nil
		case "plugins/apply":
			return json.RawMessage(`{"status":"completed","native":"succeeded","persistence":"succeeded","effect":"new-session"}`), nil
		default:
			return nil, errors.New("unexpected fixture call")
		}
	}}, env)
	native.ConfigureLibrary(s, nil)
	inventory, err := native.List(ctx, "plugin-worker", "codex")
	if err != nil || inventory.PublicSelections["probe@native"].VersionID != version.ID || inventory.PublicSelections["probe@native"].Status != "unknown" {
		t.Fatalf("native inventory lost the unconfirmed public selection: %+v %v", inventory.PublicSelections, err)
	}
	if _, err = native.Install(ctx, "plugin-worker", "codex", source.ID, "probe", true, nil); err != nil {
		t.Fatal(err)
	}
	inventory, err = native.List(ctx, "plugin-worker", "codex")
	if err != nil || len(inventory.Plugins) != 1 || len(inventory.PublicSelections) != 0 {
		t.Fatalf("private reinstall retained public attribution: %+v %v", inventory, err)
	}
}

func TestListPublicCopyStatuses(t *testing.T) {
	s := openTestStore(t)
	a, b := publicOwners(t, s)

	if _, err := s.ListPublicCopyStatuses(b, "unknown"); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("invalid kind: got %v, want ErrInvalid", err)
	}

	// Author creates 3 private instructions and publishes v1 for each.
	upToDateSrc, err := s.SaveInstruction(a, instructions.Instruction{ID: "src-uptodate", Name: "UpToDate", Agent: "codex", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	outdatedSrc, err := s.SaveInstruction(a, instructions.Instruction{ID: "src-outdated", Name: "Outdated", Agent: "codex", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	withdrawnSrc, err := s.SaveInstruction(a, instructions.Instruction{ID: "src-withdrawn", Name: "Withdrawn", Agent: "codex", Content: "v1"})
	if err != nil {
		t.Fatal(err)
	}

	pubUpToDate, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: upToDateSrc.ID, Revision: upToDateSrc.Revision})
	if err != nil {
		t.Fatal(err)
	}
	pubOutdatedV1, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: outdatedSrc.ID, Revision: outdatedSrc.Revision})
	if err != nil {
		t.Fatal(err)
	}
	pubWithdrawnV1, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: withdrawnSrc.ID, Revision: withdrawnSrc.Revision})
	if err != nil {
		t.Fatal(err)
	}

	// Consumer copies all 3 plus creates an ordinary non-copy instruction.
	copyUpToDate, err := s.CopyPublicVersion(b, pubUpToDate.ID, "Copy UpToDate")
	if err != nil {
		t.Fatal(err)
	}
	copyOutdated, err := s.CopyPublicVersion(b, pubOutdatedV1.ID, "Copy Outdated")
	if err != nil {
		t.Fatal(err)
	}
	copyWithdrawn, err := s.CopyPublicVersion(b, pubWithdrawnV1.ID, "Copy Withdrawn")
	if err != nil {
		t.Fatal(err)
	}
	privateNonCopy, err := s.SaveInstruction(b, instructions.Instruction{ID: "consumer-private", Name: "Private", Agent: "codex", Content: "private"})
	if err != nil {
		t.Fatal(err)
	}

	// Author also copies upToDate into author's own private resources to verify cross-owner isolation.
	authorCopy, err := s.CopyPublicVersion(a, pubUpToDate.ID, "Author Copy")
	if err != nil {
		t.Fatal(err)
	}

	// Author publishes v2 for outdatedSrc (active) and v2 for withdrawnSrc (then withdraws v2).
	outdatedSrc.Content = "v2"
	outdatedSrc, err = s.SaveInstruction(a, outdatedSrc)
	if err != nil {
		t.Fatal(err)
	}
	pubOutdatedV2, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: outdatedSrc.ID, Revision: outdatedSrc.Revision})
	if err != nil {
		t.Fatal(err)
	}

	withdrawnSrc.Content = "v2-withdrawn"
	withdrawnSrc, err = s.SaveInstruction(a, withdrawnSrc)
	if err != nil {
		t.Fatal(err)
	}
	pubWithdrawnV2, err := s.PublishResource(a, usecase.PublishResource{Kind: "instruction", SourceID: withdrawnSrc.ID, Revision: withdrawnSrc.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WithdrawPublicVersion(a, pubWithdrawnV2.ID); err != nil {
		t.Fatal(err)
	}

	gotB, err := s.ListPublicCopyStatuses(b, "instruction")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotB) != 3 {
		t.Fatalf("expected 3 copied statuses for consumer, got %+v", gotB)
	}
	if _, exists := gotB[privateNonCopy.ID]; exists {
		t.Fatalf("private non-copy must be omitted: %+v", gotB)
	}
	if _, exists := gotB[authorCopy]; exists {
		t.Fatalf("cross-owner copy leaked into consumer result: %+v", gotB)
	}
	wantUpToDate := usecase.PublicCopyStatus{CopyOf: pubUpToDate.ID, AppliedVersion: 1, UpdateAvailable: false}
	if gotB[copyUpToDate] != wantUpToDate {
		t.Fatalf("up-to-date copy = %+v, want %+v", gotB[copyUpToDate], wantUpToDate)
	}
	wantOutdated := usecase.PublicCopyStatus{CopyOf: pubOutdatedV1.ID, AppliedVersion: 1, UpdateAvailable: true, LatestVersionID: pubOutdatedV2.ID, LatestVersion: 2}
	if gotB[copyOutdated] != wantOutdated {
		t.Fatalf("outdated copy = %+v, want %+v", gotB[copyOutdated], wantOutdated)
	}
	wantWithdrawn := usecase.PublicCopyStatus{CopyOf: pubWithdrawnV1.ID, AppliedVersion: 1, UpdateAvailable: false}
	if gotB[copyWithdrawn] != wantWithdrawn {
		t.Fatalf("withdrawn newer version copy = %+v, want %+v", gotB[copyWithdrawn], wantWithdrawn)
	}

	gotA, err := s.ListPublicCopyStatuses(a, "instruction")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotA) != 1 || gotA[authorCopy] != wantUpToDate {
		t.Fatalf("author statuses = %+v, want only %s", gotA, authorCopy)
	}
}
