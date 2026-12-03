package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	skills "github.com/lorelum/agent-platform/internal/assembly/skills"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWorkerOrchestrationTemplateUsesExactBuiltInContent(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status) VALUES(?,?,?,?)`, "worker", "worker", "codex", "running"); err != nil {
		t.Fatal(err)
	}

	templates, err := store.ListSkillTemplates(ctx)
	if err != nil || len(templates) != 1 || templates[0].ID != skills.WorkerOrchestrationTemplateID {
		t.Fatalf("built-in template is not selectable: %+v, %v", templates, err)
	}
	snapshot, err := skills.New(store).Resolve(ctx, templates[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	outcome := skills.ContainerSkills{Operation: &skills.SkillOperation{ID: "operation", Status: "accepted"}}
	changed := snapshot
	changed.Package = snapshot.Package + "x"
	if err := store.AcceptContainerSkills(ctx, "worker", 0, 0, changed, outcome); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("modified built-in payload accepted: %v", err)
	}
	if err := store.AcceptContainerSkills(ctx, "worker", 0, 0, snapshot, outcome); err != nil {
		t.Fatalf("built-in template injection could not be accepted: %v", err)
	}
	state, err := store.GetContainerSkills(ctx, "worker")
	if err != nil || state.Operation == nil || state.Operation.ID != "operation" {
		t.Fatalf("accepted operation was not recorded: %+v, %v", state, err)
	}
}

func TestSkillsAtomicImportRejectsStaleSelectionAndDirectoryChanges(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	original := skills.Skill{ID: "existing", Name: "Original", Directory: "original", Digest: strings.Repeat("a", 64), Source: json.RawMessage(`{"kind":"upload"}`), Content: []byte("complete original content")}
	if _, err = store.SaveSkills(ctx, []skills.Skill{original}); err != nil {
		t.Fatal(err)
	}
	concurrent := original
	concurrent.Revision = 1
	concurrent.Content = []byte("current content")
	if _, err = store.SaveSkills(ctx, []skills.Skill{concurrent}); err != nil {
		t.Fatal(err)
	}
	stale := original
	stale.Revision = 1
	stale.Content = []byte("stale replacement")
	added := original
	added.ID = "new"
	added.Directory = "new"
	if _, err = store.SaveSkills(ctx, []skills.Skill{added, stale}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale import accepted: %v", err)
	}
	if _, err = store.GetSkill(ctx, added.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("failed batch committed its first selection: %v", err)
	}
	current, err := store.GetSkill(ctx, original.ID)
	if err != nil || current.Name != "Original" || string(current.Content) != "current content" {
		t.Fatalf("conflicting import changed current bytes: %+v %v", current, err)
	}
	changed := current
	changed.Directory = "different"
	if _, err = store.SaveSkills(ctx, []skills.Skill{changed}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("installation directory changed: %v", err)
	}
	current, err = store.GetSkill(ctx, original.ID)
	if err != nil || current.Directory != "original" || string(current.Content) != "current content" {
		t.Fatalf("directory conflict altered original content: %+v %v", current, err)
	}
}

func TestListSkillsReadsOnlyMetadata(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.db.SetMaxOpenConns(1)
	values := []skills.Skill{
		{ID: "z", Name: "Alpha", Directory: "z-dir", Digest: strings.Repeat("a", 64), Source: json.RawMessage(`{"kind":"upload"}`), Content: []byte("complete z content")},
		{ID: "b", Name: "Beta", Directory: "b-dir", Digest: strings.Repeat("b", 64), Source: json.RawMessage(`{"kind":"upload"}`), Content: []byte("complete b content")},
		{ID: "a", Name: "Alpha", Directory: "a-dir", Digest: strings.Repeat("c", 64), Source: json.RawMessage(`{"kind":"upload"}`), Content: []byte("complete a content")},
	}
	// SaveSkills clears returned content; keep the originals for content-reader checks.
	if _, err = store.SaveSkills(ctx, append([]skills.Skill(nil), values...)); err != nil {
		t.Fatal(err)
	}
	template, err := store.SaveSkillTemplate(ctx, skills.SkillTemplate{ID: "template", Name: "Template", Members: []string{"z", "a"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A lazy content expression fails if the list query reads it, without a
	// timing/allocation threshold or changing the real stored payloads.
	if _, err = store.db.ExecContext(ctx, `CREATE TEMP VIEW skills AS SELECT id,name,directory,revision,digest,source_json,owner_user_id,json('unreadable content') AS content FROM main.skills`); err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListSkills(ctx)
	if err != nil {
		t.Fatalf("metadata listing read content: %v", err)
	}
	want := []skills.Skill{values[2], values[0], values[1]}
	for i := range want {
		want[i].Revision = 1
		want[i].Content = nil
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("metadata/order changed: got %+v, want %+v", listed, want)
	}
	if _, err = store.db.ExecContext(ctx, `DROP VIEW temp.skills`); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSkill(ctx, "z")
	if err != nil || !bytes.Equal(got.Content, values[0].Content) {
		t.Fatalf("GetSkill content changed: %q, %v", got.Content, err)
	}
	resolved, members, err := store.ResolveSkillTemplate(ctx, template.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resolved, template) || len(members) != 2 || !bytes.Equal(members[0].Content, values[0].Content) || !bytes.Equal(members[1].Content, values[2].Content) {
		t.Fatalf("resolved content/order changed: %+v, %+v", resolved, members)
	}
}
