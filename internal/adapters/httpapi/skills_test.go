package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestBuiltInSkillTemplatePreviewsThroughOwnershipMiddleware(t *testing.T) {
	token, err := skills.NewID("test-")
	if err != nil {
		t.Fatal(err)
	}
	server := newTestServer(t, token)
	url := "/v1/skill-templates/" + skills.WorkerOrchestrationTemplateID
	handler := server.Handler()
	if response := doReq(t, handler, "POST", url+"/preview", ""); response.Code != 401 {
		t.Fatalf("unauthenticated built-in preview: %d", response.Code)
	}
	response := doReq(t, handler, "POST", url+"/preview", token)
	var preview struct {
		Replace      []string `json:"replace"`
		Confirmation string   `json:"confirmation"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &preview); response.Code != 200 || err != nil ||
		len(preview.Replace) != 1 || preview.Replace[0] != "paseo-worker-orchestration" || preview.Confirmation == "" {
		t.Fatalf("built-in initial preview: HTTP %d %s", response.Code, response.Body.String())
	}
	if response := doReq(t, handler, "DELETE", url, token); response.Code != 404 {
		t.Fatalf("built-in template is mutable: HTTP %d", response.Code)
	}
}

func TestSkillsHTTPImportTemplateAndInitialConfirmation(t *testing.T) {
	token, err := skills.NewID("test-")
	if err != nil {
		t.Fatal(err)
	}
	server := newTestServer(t, token)
	setHTTPTestCreator(server, newHTTPTestCreator(fixtureStore(server), nil, nil, nil, server.cfg, server.logger))
	request := skills.ImportRequest{Files: []skills.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("skill")}, {Path: "demo/assets/helper.bin", Mode: 0644, Data: []byte{0, 1, 255}}}}
	raw, _ := json.Marshal(request)
	if response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", "", string(raw)); response.Code != 401 {
		t.Fatalf("unauthenticated content access: %d", response.Code)
	}
	response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("preview: %d %s", response.Code, response.Body.String())
	}
	var preview struct {
		Candidates []skills.Candidate `json:"candidates"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	request.Selections = []skills.Selection{{Path: "demo", Digest: preview.Candidates[0].Digest, Name: "Demo", Directory: "demo"}}
	raw, _ = json.Marshal(request)
	response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/import", token, string(raw))
	if response.Code != 200 {
		t.Fatalf("import: %d %s", response.Code, response.Body.String())
	}
	var imported struct {
		Items []skills.Skill `json:"items"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &imported); err != nil {
		t.Fatal(err)
	}
	templateBody, _ := json.Marshal(map[string]any{"name": "Template", "members": []string{imported.Items[0].ID}})
	response = doBodyReq(t, server.Handler(), "POST", "/v1/skill-templates", token, string(templateBody))
	if response.Code != 201 {
		t.Fatalf("template: %d %s", response.Code, response.Body.String())
	}
	var template skills.SkillTemplate
	if err = json.Unmarshal(response.Body.Bytes(), &template); err != nil {
		t.Fatal(err)
	}
	response = doReq(t, server.Handler(), "POST", "/v1/skill-templates/"+template.ID+"/preview", token)
	if response.Code != 200 {
		t.Fatalf("initial preview: %d %s", response.Code, response.Body.String())
	}
	var initial struct {
		Replace      []string `json:"replace"`
		Confirmation string   `json:"confirmation"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Replace) != 1 || initial.Replace[0] != "demo" || initial.Confirmation == "" {
		t.Fatalf("inaccurate initial confirmation: %+v", initial)
	}
	content, err := fixtureStore(server).GetSkill(context.Background(), imported.Items[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var files []skills.File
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
	raw, err := json.Marshal(skills.ImportRequest{Files: []skills.File{{Path: "demo/SKILL.md", Mode: 0644, Data: bytes.Repeat([]byte("x"), skills.MaxFile+1)}}})
	if err != nil {
		t.Fatal(err)
	}
	response := doBodyReq(t, server.Handler(), "POST", "/v1/skill-imports/preview", "skills-limit-test", string(raw))
	var body apiErrorResponse
	if err = json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != 413 || body.Error.Code != "SKILLS_LIMIT_EXCEEDED" || !strings.Contains(body.Error.Message, strconv.Itoa(skills.MaxFile+1)) || !strings.Contains(body.Error.Message, strconv.Itoa(skills.MaxFile)) {
		t.Fatalf("wrong skills size error: %d %s", response.Code, response.Body.String())
	}
	if status, code, message := classifyAPIError(apperr.ErrLimit); status != 409 || code != "CONFLICT" || message != "container limit reached" {
		t.Fatalf("container quota changed: %d %s %s", status, code, message)
	}
}

func TestSkillsLimitErrorsStayDistinctFromContainerQuota(t *testing.T) {
	random := make([]byte, skills.MaxCompressed+65536)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(random)
	_, _, compressedErr := skills.Pack([]skills.Content{{Directory: "demo", Files: []skills.File{{Path: "SKILL.md", Mode: 0644, Data: random[:len(random)/2]}, {Path: "data.bin", Mode: 0644, Data: random[len(random)/2:]}}}})
	files := make([]skills.File, 5)
	for i := range files {
		files[i] = skills.File{Path: fmt.Sprintf("file-%d", i), Mode: 0644, Data: make([]byte, skills.MaxFile)}
	}
	_, archiveErr := skills.ReadArchive(make([]byte, skills.MaxUpload+1), "zip")
	for name, err := range map[string]error{
		"single-file": skills.ValidateFiles([]skills.File{{Path: "SKILL.md", Mode: 0644, Data: make([]byte, skills.MaxFile+1)}}),
		"expanded":    skills.ValidateFiles(files),
		"compressed":  compressedErr,
		"archive":     archiveErr,
		"frame":       skills.ValidateSkillsFrame(skills.SkillsRequest{Package: strings.Repeat("x", 4<<20)}),
	} {
		t.Run(name, func(t *testing.T) {
			if !errors.Is(err, skills.ErrLimit) || errors.Is(err, apperr.ErrLimit) {
				t.Fatalf("wrong limit type: %v", err)
			}
			status, code, message := classifyAPIError(fmt.Errorf("private detail must not escape: %w", err))
			if status != 413 || code != "SKILLS_LIMIT_EXCEEDED" || strings.Contains(message, "private detail") {
				t.Fatalf("wrong limit mapping: %d %s %s", status, code, message)
			}
			var limit *skills.LimitError
			if errors.As(err, &limit) && (!strings.Contains(message, limit.Resource) || !strings.Contains(message, strconv.Itoa(limit.Actual)) || !strings.Contains(message, strconv.Itoa(limit.Maximum))) {
				t.Fatalf("limit detail lost: %s", message)
			}
		})
	}
}

type historicalSkillsRuntime struct{ calls int }

func (r *historicalSkillsRuntime) Call(context.Context, string, string, any) (json.RawMessage, error) {
	r.calls++
	return nil, errors.New("historical operation must not call worker")
}

func TestSkillsHistoricalRemoveReceipt(t *testing.T) {
	ctx := context.Background()
	const token = "historical-skills-test"
	server := newTestServer(t, token)
	store := fixtureStore(server)
	admin, err := server.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	setHTTPTestCreator(server, newHTTPTestCreator(store, nil, nil, nil, server.cfg, server.logger))
	if err := registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "historical", Name: "historical", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSkillTemplate(ctx, skills.SkillTemplate{ID: "empty", Name: "empty", Members: []string{}}, 0); err != nil {
		t.Fatal(err)
	}
	snapshot, err := skills.New(store).Resolve(ctx, "empty")
	if err != nil {
		t.Fatal(err)
	}
	state := skills.ContainerSkills{Directories: []string{"old"}, Operation: &skills.SkillOperation{
		ID: "legacy", Digest: snapshot.Digest, Status: "dispatched", Items: []skills.SkillOutcome{{Directory: "old", Action: "remove", Status: "unknown"}},
	}}
	if err = store.AcceptContainerSkills(ctx, "historical", 0, 0, snapshot, state); err != nil {
		t.Fatal(err)
	}
	runtime := &historicalSkillsRuntime{}
	setHTTPRuntime(server, runtime)
	server.skillsApp.CheckInitialSkills(ctx, "historical")
	response := doReq(t, server.Handler(), http.MethodGet, "/v1/containers/historical/skills", token)
	body := response.Body.Bytes()
	var summary struct {
		Operation *injectionOperation `json:"operation"`
	}
	if err = json.Unmarshal(body, &summary); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || summary.Operation == nil || summary.Operation.ID != "legacy" || summary.Operation.Status != "unknown" {
		t.Fatalf("historical status unavailable: %d %s", response.Code, body)
	}
	state, err = store.GetContainerSkills(ctx, "historical")
	if err != nil {
		t.Fatal(err)
	}
	if state.Operation == nil || state.Operation.Status != "unknown" ||
		len(state.Operation.Items) != 1 || state.Operation.Items[0].Action != "remove" ||
		len(state.Directories) != 1 || state.Directories[0] != "old" || runtime.calls != 0 {
		t.Fatalf("historical receipt changed or replayed: HTTP=%d body=%s worker calls=%d", response.Code, body, runtime.calls)
	}
}
