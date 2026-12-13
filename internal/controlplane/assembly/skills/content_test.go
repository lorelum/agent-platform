package skills_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestCurrentContentIdentityAndConfirmation(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hub := New(store)
	files := []File{{Path: "source/demo/SKILL.md", Mode: 0644, Data: []byte("skill")}, {Path: "source/demo/references/help.txt", Mode: 0644, Data: []byte("original")}}
	candidates, err := Candidates(files)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("identify: %v %v", candidates, err)
	}
	pick := Selection{Path: candidates[0].Path, Digest: candidates[0].Digest, Name: "Demo", Directory: "demo"}
	first, err := hub.Import(ctx, files, Source{Kind: "upload"}, []Selection{pick})
	if err != nil {
		t.Fatal(err)
	}
	second, err := hub.Import(ctx, files, Source{Kind: "upload"}, []Selection{pick})
	if err != nil {
		t.Fatal(err)
	}
	if first[0].ID == second[0].ID {
		t.Fatal("same-name sources silently merged")
	}
	_, err = store.SaveSkillTemplate(ctx, SkillTemplate{ID: "conflict", Name: "Conflict", Members: []string{first[0].ID, second[0].ID}}, 0)
	if !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("duplicate directory accepted: %v", err)
	}
	_, err = store.SaveSkillTemplate(ctx, SkillTemplate{ID: "template", Name: "Template", Members: []string{first[0].ID}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, err := hub.Resolve(ctx, "template")
	if err != nil {
		t.Fatal(err)
	}
	files[1].Data = []byte("updated")
	candidates, err = Candidates(files)
	if err != nil {
		t.Fatal(err)
	}
	pick.ID = first[0].ID
	pick.Revision = 1
	pick.Digest = candidates[0].Digest
	updated, err := hub.Import(ctx, files, Source{Kind: "upload"}, []Selection{pick})
	if err != nil {
		t.Fatal(err)
	}
	if updated[0].ID != first[0].ID || updated[0].Revision != 2 {
		t.Fatal("explicit update changed identity")
	}
	after, err := hub.Resolve(ctx, "template")
	if err != nil {
		t.Fatal(err)
	}
	if before.Digest == after.Digest || before.Package == after.Package {
		t.Fatal("current helper-file update not reflected")
	}
	stored, err := store.GetSkill(ctx, first[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var content []File
	if err = json.Unmarshal(stored.Content, &content); err != nil {
		t.Fatal(err)
	}
	if len(content) != 2 || string(content[1].Data) != "updated" {
		t.Fatalf("helper bytes lost: %v", content)
	}
	pick.Directory = "renamed"
	if _, err = hub.Import(ctx, files, Source{Kind: "upload"}, []Selection{pick}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("immutable directory changed: %v", err)
	}
}

func TestPackLargeTemplatePreservesContent(t *testing.T) {
	data := make([]byte, 1024*1024+65536)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(data)
	contents := []Content{{Directory: "demo", Files: []File{{Path: "SKILL.md", Mode: 0644, Data: data}}}}
	packed, digest, err := Pack(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateSkillsFrame(SkillsRequest{Package: packed, Digest: digest}); err != nil {
		t.Fatal(err)
	}
	compressed, err := base64.StdEncoding.DecodeString(packed)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	raw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []Content
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 1 || len(decoded[0].Files) != 1 || !bytes.Equal(decoded[0].Files[0].Data, data) || Hash(raw) != digest {
		t.Fatal("large package lost content or digest identity")
	}
}
func TestImportAcceptsGitHubPAXArchive(t *testing.T) {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "synthetic-commit"}}); err != nil {
		t.Fatal(err)
	}
	body := []byte("# Demo skill")
	if err := tw.WriteHeader(&tar.Header{Name: "repository-main/demo/SKILL.md", Mode: 0644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := ReadArchive(b.Bytes(), "tgz")
	if err != nil || len(files) != 1 || files[0].Path != "repository-main/demo/SKILL.md" || !bytes.Equal(files[0].Data, body) {
		t.Fatalf("GitHub archive metadata changed skill content: %v, %v", files, err)
	}
}

func TestImportRejectsUnsafeAndOversizedArchives(t *testing.T) {
	for _, entry := range []struct {
		name string
		kind byte
		data []byte
	}{{"../escape", tar.TypeReg, []byte("x")}, {"safe/link", tar.TypeSymlink, nil}, {"safe/hard", tar.TypeLink, nil}, {"safe/huge", tar.TypeReg, bytes.Repeat([]byte("x"), MaxFile+1)}} {
		t.Run(entry.name, func(t *testing.T) {
			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0644, Typeflag: entry.kind, Size: int64(len(entry.data)), Linkname: "outside"}); err != nil {
				t.Fatal(err)
			}
			if len(entry.data) > 0 {
				if _, err := tw.Write(entry.data); err != nil {
					t.Fatal(err)
				}
			}
			tw.Close()
			gz.Close()
			if _, err := ReadArchive(b.Bytes(), "tgz"); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
	files := []File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("x")}, {Path: "demo/SKILL.md", Mode: 0644, Data: []byte("y")}}
	if _, err := Candidates(files); err == nil {
		t.Fatal("duplicate file accepted")
	}
}

func TestCandidatesUseNativeName(t *testing.T) {
	for _, tc := range []struct{ path, content, want string }{
		{"repository/different-folder/SKILL.md", "---\nname: code-review\ndescription: Review code\n---\n# Review", "code-review"},
		{"SKILL.md", "---\r\nname: root-skill\r\n---\r\nInstructions", "root-skill"},
		{"legacy/SKILL.md", "# Legacy instructions", "legacy"},
	} {
		got, err := Candidates([]File{{Path: tc.path, Mode: 0644, Data: []byte(tc.content)}})
		if err != nil || len(got) != 1 || got[0].Name != tc.want {
			t.Fatalf("%s: candidates=%v err=%v; want name %s", tc.path, got, err, tc.want)
		}
	}
}
