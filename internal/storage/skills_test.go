package storage

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillsAtomicImportRejectsStaleSelectionAndDirectoryChanges(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	original := Skill{ID: "existing", Name: "Original", Directory: "original", Digest: strings.Repeat("a", 64), Source: json.RawMessage(`{"kind":"upload"}`), Content: []byte("complete original content")}
	if _, err = store.SaveSkills(ctx, []Skill{original}); err != nil {
		t.Fatal(err)
	}
	if err = store.RenameSkill(ctx, original.ID, "Concurrent rename", 1); err != nil {
		t.Fatal(err)
	}
	stale := original
	stale.Revision = 1
	stale.Content = []byte("stale replacement")
	added := original
	added.ID = "new"
	added.Directory = "new"
	if _, err = store.SaveSkills(ctx, []Skill{added, stale}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale import accepted: %v", err)
	}
	if _, err = store.GetSkill(ctx, added.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed batch committed its first selection: %v", err)
	}
	current, err := store.GetSkill(ctx, original.ID)
	if err != nil || current.Name != "Concurrent rename" || string(current.Content) != "complete original content" {
		t.Fatalf("conflicting import changed current bytes: %+v %v", current, err)
	}
	changed := current
	changed.Directory = "different"
	if _, err = store.SaveSkills(ctx, []Skill{changed}); !errors.Is(err, ErrConflict) {
		t.Fatalf("installation directory changed: %v", err)
	}
	current, err = store.GetSkill(ctx, original.ID)
	if err != nil || current.Directory != "original" || string(current.Content) != "complete original content" {
		t.Fatalf("directory conflict altered original content: %+v %v", current, err)
	}
}
