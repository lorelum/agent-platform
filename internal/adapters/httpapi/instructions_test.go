package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/settings"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInstructionHTTPCurrentContentAndRevision(t *testing.T) {
	token := rand.Text()
	s := newTestServer(t, token)
	body := `{"name":"Named","agent":"codex","content":""}`
	if r := doBodyReq(t, s.Handler(), "POST", "/v1/instructions", "", body); r.Code != 401 {
		t.Fatalf("unauthed write: %d", r.Code)
	}
	r := doBodyReq(t, s.Handler(), "POST", "/v1/instructions", token, body)
	if r.Code != 201 {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	var v instructions.Instruction
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	readCurrent := func() instructions.Instruction {
		t.Helper()
		response := doReq(t, s.Handler(), "GET", "/v1/instructions/"+v.ID, token)
		if response.Code != 200 {
			t.Fatalf("read current: %d %s", response.Code, response.Body.String())
		}
		var current instructions.Instruction
		if err := json.Unmarshal(response.Body.Bytes(), &current); err != nil {
			t.Fatal(err)
		}
		return current
	}
	v = readCurrent()
	original := v
	if v.Name != "Named" || v.Content != "" || v.Agent != "codex" {
		t.Fatalf("empty content not persisted: %+v", v)
	}
	for _, payload := range []string{`{"name":"Missing content","agent":"omp","revision":1}`, `{"name":"Unknown","agent":"unknown","content":"","revision":1}`} {
		if r = doBodyReq(t, s.Handler(), "PUT", "/v1/instructions/"+v.ID, token, payload); r.Code != 400 {
			t.Fatalf("invalid content accepted: %d %s", r.Code, r.Body.String())
		}
	}
	if current := readCurrent(); current != original {
		t.Fatalf("invalid requests changed stored content: %+v", current)
	}
	v.Content = strings.Repeat("界", 22000)
	raw, _ := json.Marshal(map[string]any{"name": v.Name, "agent": v.Agent, "revision": v.Revision, "content": v.Content})
	if r = doBodyReq(t, s.Handler(), "PUT", "/v1/instructions/"+v.ID, token, string(raw)); r.Code != 400 {
		t.Fatalf("byte limit bypassed: %d", r.Code)
	}
	if current := readCurrent(); current != original {
		t.Fatalf("oversized request changed stored content: %+v", current)
	}
	v.Content = "new"
	raw, _ = json.Marshal(map[string]any{"name": v.Name, "agent": v.Agent, "revision": v.Revision, "content": v.Content})
	if r = doBodyReq(t, s.Handler(), "PUT", "/v1/instructions/"+v.ID, token, string(raw)); r.Code != 200 {
		t.Fatalf("update failed: %d %s", r.Code, r.Body.String())
	}
	updated := readCurrent()
	if updated.Content != "new" || updated.Revision <= original.Revision {
		t.Fatalf("update not persisted with new revision: %+v", updated)
	}
	if r = doBodyReq(t, s.Handler(), "PUT", "/v1/instructions/"+v.ID, token, string(raw)); r.Code != 409 {
		t.Fatalf("stale revision accepted: %d", r.Code)
	}
	if current := readCurrent(); current != updated {
		t.Fatalf("stale revision changed stored content: %+v", current)
	}
}

// Opt-in final-image proof: real HTTP handlers, authenticated workerops TCP,
// real native paths, public Paseo Reload and original persistent mounts.
func TestInstructionsNativeHTTPChain(t *testing.T) {
	phase := os.Getenv("AP_INSTRUCTIONS_NATIVE_PHASE")
	if phase == "" {
		t.Skip("isolated final-image smoke only")
	}
	ctx := context.Background()
	db := filepath.Join("/var/lib/instructions-smoke-cp", "control.db")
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
	token := rand.Text()
	s := newServer(&config.Config{APIToken: token}, store, nil, nil, nil)
	setHTTPTestCreator(s, newHTTPTestCreator(store, nil, nil, nil, s.cfg, s.logger))
	fixture := k8stest.NewTokenFixture(t)
	ipcToken, err := fixture.Source.GetOrCreate(ctx, "instructions-native")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("IPC_TOKEN_FILE"), []byte(ipcToken), 0600); err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(s.logger, fixture.Source)
	defer manager.Unregister(ctx, "instructions-native")
	registerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = manager.Register(registerCtx, "instructions-native", "127.0.0.1:4600")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	setHTTPRuntime(s, manager)
	if phase == "install" {
		combination, e := store.GetResidentCandidate(ctx)
		if e != nil {
			t.Fatal(e)
		}
		// The HTTP fixture candidate is Codex-only; smoke image also contains locked OMP.
		combination.Agents["omp"] = combination.Agents["codex"]
		raw, _ := json.Marshal(environment.K8sRefs{Complete: true, Combination: &combination, VolumeClaims: map[string]string{"codex-home": "original-codex", "omp-state": "original-omp"}})
		if err = registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "instructions-native", Name: "instructions-native", Framework: "codex", Status: "running", ConfigJSON: "{}", K8sRefsJSON: string(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, agent := range []string{"codex", "omp"} {
		profiles, e := store.ListInstructions(ctx)
		if e != nil {
			t.Fatal(e)
		}
		v := instructions.Instruction{Name: "Native " + agent, Agent: agent, Content: "instructions336-" + agent + "-" + phase}
		for _, existing := range profiles {
			if existing.Agent == agent {
				v.ID = existing.ID
				v.Revision = existing.Revision
			}
		}
		raw, _ := json.Marshal(map[string]any{"name": v.Name, "agent": v.Agent, "revision": v.Revision, "content": v.Content})
		path := "/v1/instructions"
		method := "POST"
		want := 201
		if v.ID != "" {
			path += "/" + v.ID
			method = "PUT"
			want = 200
		}
		response := doBodyReq(t, s.Handler(), method, path, token, string(raw))
		if response.Code != want {
			t.Fatalf("library HTTP %d %s", response.Code, response.Body.String())
		}
		if err = json.Unmarshal(response.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if phase == "platform-only" {
			continue
		}
		req := instructions.InstructionRequest{Agent: agent, ConfigID: v.ID, Reload: phase == "reload"}
		raw, _ = json.Marshal(req)
		response = doBodyReq(t, s.Handler(), "POST", "/v1/containers/instructions-native/instructions/preview", token, string(raw))
		if response.Code != 200 {
			t.Fatalf("preview %d %s", response.Code, response.Body.String())
		}
		var preview instructions.InstructionPreview
		if err = json.Unmarshal(response.Body.Bytes(), &preview); err != nil {
			t.Fatal(err)
		}
		req.Confirmation = preview.Confirmation
		raw, _ = json.Marshal(req)
		response = doBodyReq(t, s.Handler(), "POST", "/v1/containers/instructions-native/instructions", token, string(raw))
		if response.Code != 202 {
			t.Fatalf("accept %d %s", response.Code, response.Body.String())
		}
		deadline := time.Now().Add(250 * time.Second)
		var state instructions.ContainerInstruction
		for {
			state, err = store.GetContainerInstruction(ctx, "instructions-native", agent)
			if err != nil {
				t.Fatal(err)
			}
			if state.Operation.Status != "accepted" && state.Operation.Status != "dispatched" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("instruction operation timeout")
			}
			time.Sleep(25 * time.Millisecond)
		}
		if state.Operation.Status != "completed" || state.Operation.File != "succeeded" || state.Operation.Adoption != "unknown" {
			t.Fatalf("incorrect file/adoption result: %+v", state.Operation)
		}
		if phase == "reload" {
			var expected map[string]struct {
				Normal   string   `json:"normal"`
				Blank    string   `json:"blank"`
				Excluded []string `json:"excluded"`
			}
			descriptor, e := os.ReadFile("/tmp/instructions-native-sessions.json")
			if e != nil {
				t.Fatal(e)
			}
			if err = json.Unmarshal(descriptor, &expected); err != nil {
				t.Fatal(err)
			}
			var native struct {
				Sessions []struct {
					AgentID string `json:"agentId"`
					Status  string `json:"status"`
				} `json:"sessions"`
			}
			if err = json.Unmarshal(state.Operation.Native, &native); err != nil {
				t.Fatal(err)
			}
			results := map[string]string{}
			for _, session := range native.Sessions {
				results[session.AgentID] = session.Status
			}
			if results[expected[agent].Normal] != "succeeded" || results[expected[agent].Blank] != "failed" || len(results) != 2 {
				t.Fatalf("incorrect targeted native results: %s", state.Operation.Native)
			}
		}
		t.Logf("%s: real HTTP/authenticated IPC file=%s; adoption=%s; reload=%t", agent, state.Operation.File, state.Operation.Adoption, req.Reload)
	}
}
