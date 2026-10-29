package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/resident"
	"github.com/lorelum/agent-platform/internal/skillhub"
	"github.com/lorelum/agent-platform/internal/storage"
)

func TestSkillsHTTPImportTemplateAndInitialConfirmation(t *testing.T) {
	token, err := skillhub.NewID("test-")
	if err != nil {
		t.Fatal(err)
	}
	server := newTestServer(t, token)
	server.creator = resident.NewCreator(server.store, nil, nil, nil, server.cfg, server.logger)
	request := skillImportRequest{Files: []skillhub.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("skill")}, {Path: "demo/assets/helper.bin", Mode: 0644, Data: []byte{0, 1, 255}}}}
	raw, _ := json.Marshal(request)
	if response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", "", string(raw)); response.Code != 401 {
		t.Fatalf("unauthenticated content access: %d", response.Code)
	}
	response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("preview: %d %s", response.Code, response.Body.String())
	}
	var preview struct {
		Candidates []skillhub.Candidate `json:"candidates"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	request.Selections = []skillhub.Selection{{Path: "demo", Digest: preview.Candidates[0].Digest, Name: "Demo", Directory: "demo"}}
	raw, _ = json.Marshal(request)
	response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/import", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("import: %d %s", response.Code, response.Body.String())
	}
	var imported struct {
		Items []storage.Skill `json:"items"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &imported); err != nil {
		t.Fatal(err)
	}
	templateBody, _ := json.Marshal(map[string]any{"name": "Template", "members": []string{imported.Items[0].ID}})
	response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-templates", token, string(templateBody))
	if response.Code != 201 {
		t.Fatalf("template: %d %s", response.Code, response.Body.String())
	}
	var template storage.SkillTemplate
	if err = json.Unmarshal(response.Body.Bytes(), &template); err != nil {
		t.Fatal(err)
	}
	response = doReq(t, server.Handler(), "POST", "/v1/skill-templates/"+template.ID+"/preview", token)
	if response.Code != 200 {
		t.Fatalf("initial preview: %d %s", response.Code, response.Body.String())
	}
	var initial resident.SkillsPreview
	if err = json.Unmarshal(response.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Replace) != 1 || initial.Replace[0] != "demo" || len(initial.Snapshot.Members) != 1 || initial.Confirmation == "" {
		t.Fatalf("inaccurate initial confirmation: %+v", initial)
	}
	content, err := server.store.GetSkill(context.Background(), imported.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var files []skillhub.File
	if err = json.Unmarshal(content.Content, &files); err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || len(files[1].Data) != 3 || files[1].Data[2] != 255 {
		t.Fatalf("binary helper not preserved: %+v", files)
	}
	response = doReq(t, server.Handler(), "DELETE", "/v1/skills/"+content.ID, token)
	if response.Code != 409 {
		t.Fatalf("referenced skill deleted: %d", response.Code)
	}
}

func TestSkillsHTTPOversizedFileIsNotContainerQuota(t *testing.T) {
	server := newTestServer(t, "skills-limit-test")
	raw, err := json.Marshal(skillImportRequest{Files: []skillhub.File{{Path: "demo/SKILL.md", Mode: 0644, Data: bytes.Repeat([]byte("x"), skillhub.MaxFile+1)}}})
	if err != nil {
		t.Fatal(err)
	}
	response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", "skills-limit-test", string(raw))
	var body apiErrorResponse
	if err = json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != 413 || body.Error.Code != "SKILLS_LIMIT_EXCEEDED" || body.Error.Message != "skills content or request exceeds size or file-count limits" {
		t.Fatalf("wrong skills size error: %d %s", response.Code, response.Body.String())
	}
	if status, code, message := classifyAPIError(storage.ErrLimit); status != 409 || code != "CONFLICT" || message != "container limit reached" {
		t.Fatalf("container quota changed: %d %s %s", status, code, message)
	}
}

func TestSkillsLimitErrorsStayDistinctFromContainerQuota(t *testing.T) {
	random := make([]byte, skillhub.MaxCompressed+65536)
	_, _ = rand.New(rand.NewSource(1)).Read(random)
	_, _, compressedErr := skillhub.Pack([]skillhub.Content{{Directory: "demo", Files: []skillhub.File{{Path: "SKILL.md", Mode: 0644, Data: random}}}})
	files := make([]skillhub.File, 5)
	for i := range files {
		files[i] = skillhub.File{Path: fmt.Sprintf("file-%d", i), Mode: 0644, Data: make([]byte, skillhub.MaxFile)}
	}
	_, archiveErr := skillhub.ReadArchive(make([]byte, skillhub.MaxUpload+1), "zip")
	for name, err := range map[string]error{
		"single-file": skillhub.ValidateFiles([]skillhub.File{{Path: "SKILL.md", Mode: 0644, Data: make([]byte, skillhub.MaxFile+1)}}),
		"expanded":    skillhub.ValidateFiles(files),
		"compressed":  compressedErr,
		"archive":     archiveErr,
		"frame":       resident.ValidateSkillsFrame(resident.SkillsRequest{Remove: []string{strings.Repeat("x", 1<<20)}}),
	} {
		t.Run(name, func(t *testing.T) {
			if !errors.Is(err, skillhub.ErrLimit) || errors.Is(err, storage.ErrLimit) {
				t.Fatalf("wrong limit type: %v", err)
			}
			status, code, message := classifyAPIError(fmt.Errorf("private detail must not escape: %w", err))
			if status != 413 || code != "SKILLS_LIMIT_EXCEEDED" || message != "skills content or request exceeds size or file-count limits" {
				t.Fatalf("wrong limit mapping: %d %s %s", status, code, message)
			}
		})
	}
}
