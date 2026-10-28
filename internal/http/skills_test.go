package http

import (
	"context"
	"encoding/json"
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
