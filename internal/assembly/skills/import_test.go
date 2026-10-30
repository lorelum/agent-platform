package skills_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

func TestImportSourceSelectionAndPreviewDoNotWrite(t *testing.T) {
	ctx := context.Background()
	service := skills.New(nil)
	files := []skills.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("# Demo")}}
	for _, req := range []skills.ImportRequest{
		{},
		{Files: files, Archive: []byte{}},
		{Files: files, Repository: "owner/repo"},
	} {
		_, err := service.PrepareImport(ctx, req, true, nil)
		if !errors.Is(err, apperr.ErrInvalid) || err.Error() != "choose exactly one directory upload, archive, or public GitHub repository" {
			t.Fatalf("ambiguous or missing source accepted: %v", err)
		}
	}
	preview, err := service.PrepareImport(ctx, skills.ImportRequest{Files: files}, true, nil)
	if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Path != "demo" || preview.Source.Kind != "upload" || preview.Items != nil {
		t.Fatalf("directory preview changed: %+v %v", preview, err)
	}
	_, err = service.PrepareImport(ctx, skills.ImportRequest{Files: files}, false, nil)
	if !errors.Is(err, apperr.ErrInvalid) || err.Error() != "select identified skills before importing" {
		t.Fatalf("unselected import accepted: %v", err)
	}
}

func TestPreparedImportPersistsIdentifiedBytes(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	service := skills.New(store)
	files := []skills.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("# Demo")}}
	req := skills.ImportRequest{Files: files}
	preview, err := service.PrepareImport(ctx, req, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Selections = []skills.Selection{{Path: "demo", Digest: preview.Candidates[0].Digest, Name: "Demo", Directory: "demo"}}
	result, err := service.PrepareImport(ctx, req, false, nil)
	if err != nil || len(result.Items) != 1 {
		t.Fatalf("import: %+v %v", result, err)
	}
	stored, err := store.GetSkill(ctx, result.Items[0].ID)
	if err != nil || stored.Digest != preview.Candidates[0].Digest || stored.Directory != "demo" {
		t.Fatalf("identified bytes not persisted: %+v %v", stored, err)
	}
}
