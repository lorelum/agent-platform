package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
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
