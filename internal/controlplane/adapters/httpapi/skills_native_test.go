package httpapi

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Opt-in final-image smoke: actual HTTP handlers -> Manager TCP -> TS -> local
// Paseo/native programs. Kubernetes token ownership uses the official fake fixture.
func TestSkillsNativeHTTPChain(t *testing.T) {
	phase := os.Getenv("AP_SKILLS_NATIVE_PHASE")
	if phase == "" {
		t.Skip("run only in the isolated skills final-image smoke")
	}
	ctx := context.Background()
	db := filepath.Join("/var/lib/skills-smoke-cp", "control.db")
	var store *sqlite.Store
	var err error
	if phase == "install" {
		store, err = openHTTPFixtureStore(ctx, db)
	} else {
		store, err = sqlite.Open(ctx, db)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	token, err := skills.NewID("test-")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(&config.Config{APIToken: token}, store, nil, nil, nil)
	setHTTPTestCreator(server, newHTTPTestCreator(store, nil, nil, nil, server.cfg, server.logger))
	fixture := k8stest.NewTokenFixture(t)
	ipcToken, err := fixture.Source.GetOrCreate(ctx, "skills-native")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("IPC_TOKEN_FILE"), []byte(ipcToken), 0600); err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(server.logger, fixture.Source)
	defer manager.Unregister(ctx, "skills-native")
	registerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = manager.Register(registerCtx, "skills-native", "127.0.0.1:4600")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	setHTTPRuntime(server, manager)
	if phase == "install" {
		combination, err := store.GetResidentCandidate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		parsed := environment.K8sRefs{Complete: true, Combination: &combination, VolumeClaims: map[string]string{"worker-content": "skills-native-content"}}
		raw, _ := json.Marshal(parsed)
		if err = registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "skills-native", Name: "skills-native", Framework: "codex", Status: "running", ConfigJSON: "{}", K8sRefsJSON: string(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	version := "before"
	if phase != "install" {
		version = "after"
	}
	if phase == "platform-only" {
		version = "platform-only"
	}
	request := skills.ImportRequest{Files: []skills.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("---\nname: demo\ndescription: skills334-" + version + " shared helper reader\n---\nRead references/helper.txt for the exact current marker.\n")}, {Path: "demo/references/helper.txt", Mode: 0644, Data: []byte("skills334-helper-" + version + "\n")}}}
	raw, _ := json.Marshal(request)
	response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("identify HTTP %d", response.Code)
	}
	var identified struct {
		Candidates []skills.Candidate `json:"candidates"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &identified); err != nil {
		t.Fatal(err)
	}
	existing, err := store.ListSkills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pick := skills.Selection{Path: "demo", Digest: identified.Candidates[0].Digest, Name: "Native demo", Directory: "demo"}
	if len(existing) > 0 {
		pick.ID = existing[0].ID
		pick.Revision = existing[0].Revision
	}
	request.Selections = []skills.Selection{pick}
	raw, _ = json.Marshal(request)
	response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/import", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("import HTTP %d: %s", response.Code, response.Body.String())
	}
	existing, err = store.ListSkills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := store.ListSkillTemplates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var templateID string
	for _, template := range templates {
		if template.Name == "Native template" {
			templateID = template.ID
			break
		}
	}
	if templateID == "" {
		body, _ := json.Marshal(map[string]any{"name": "Native template", "members": []string{existing[0].ID}})
		response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-templates", token, string(body))
		if response.Code != 201 {
			t.Fatalf("create template HTTP %d", response.Code)
		}
		var template skills.SkillTemplate
		if err = json.Unmarshal(response.Body.Bytes(), &template); err != nil {
			t.Fatal(err)
		}
		templateID = template.ID
	}
	if phase == "platform-only" {
		t.Log("platform current content changed without injection")
		return
	}
	body, _ := json.Marshal(map[string]any{"templateId": templateID, "reload": phase == "reload"})
	response = doBodyReq(t, server.Handler(), "POST", "/v1/containers/skills-native/skills/preview", token, string(body))
	if response.Code != 200 {
		t.Fatalf("preview HTTP %d: %s", response.Code, response.Body.String())
	}
	var preview skills.SkillsPreview
	if err = json.Unmarshal(response.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]any{"templateId": templateID, "reload": phase == "reload", "confirmation": preview.Confirmation})
	response = doBodyReq(t, server.Handler(), "POST", "/v1/containers/skills-native/skills", token, string(body))
	if response.Code != 202 {
		t.Fatalf("accept HTTP %d: %s", response.Code, response.Body.String())
	}
	var state skills.ContainerSkills
	deadline := time.Now().Add(250 * time.Second)
	for {
		response = doReq(t, server.Handler(), "GET", "/v1/containers/skills-native/skills", token)
		if response.Code != 200 {
			t.Fatal("status unavailable")
		}
		if err = json.Unmarshal(response.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		if state.Operation != nil && state.Operation.Status != "accepted" && state.Operation.Status != "dispatched" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("skills operation did not finish")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if phase == "reload" && state.Operation.Status != "partial" {
		t.Fatalf("failed reload was not reflected in HTTP summary: %+v", state.Operation)
	}
	state, err = store.GetContainerSkills(ctx, "skills-native")
	if err != nil {
		t.Fatal(err)
	}
	if state.Operation.Status != "completed" || len(state.Operation.Items) != 1 || state.Operation.Items[0].Status != "succeeded" {
		t.Fatalf("files unconfirmed: %+v", state.Operation)
	}
	if phase == "reload" && state.Operation.ReloadStatus != "partial" {
		t.Fatalf("partial native Reload result lost: %+v", state.Operation)
	}
	t.Logf("HTTP -> authenticated IPC -> actual files; phase=%s, file result=%s", phase, state.Operation.Status)
}
