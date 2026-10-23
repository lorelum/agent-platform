package codex

import (
	"encoding/json"
	"testing"
)

func TestCatalogActivationEvidence(t *testing.T) {
	good := `{"catalogSHA256":"h","file":{"status":"succeeded"},"discovery":{"status":"succeeded"},"directories":[{"cwd":"/workspace","status":"succeeded"}],"sessions":[]}`
	r, err := decodeCatalogActivation(json.RawMessage(good), "h")
	if err != nil || r.Status() != "activated" {
		t.Fatalf("empty target set with confirmed directory: %+v %v", r, err)
	}
	for _, raw := range []string{`{bad`, `{}`, `{"restarted":true}`, `{"catalogSHA256":"h","file":{"status":"succeeded"},"discovery":{"status":"succeeded"},"directories":[],"sessions":[]}`} {
		if _, err := decodeCatalogActivation(json.RawMessage(raw), "h"); err == nil {
			t.Fatalf("unconfirmed evidence accepted: %s", raw)
		}
	}
	if _, err := decodeCatalogActivation(json.RawMessage(good), "different"); err == nil {
		t.Fatal("wrong file accepted")
	}
	for _, tc := range []struct{ status, want string }{{"succeeded", "activated"}, {"failed", "partial"}, {"skipped", "partial"}, {"unknown", "unknown"}} {
		r.Sessions = []SessionActivation{{AgentID: "a", CWD: "/workspace", ActivationOutcome: ActivationOutcome{Status: tc.status}}}
		if got := r.Status(); got != tc.want {
			t.Fatalf("session %s: got %s want %s", tc.status, got, tc.want)
		}
	}
	r.Directories[0].Status = "failed"
	r.Sessions[0].Status = "succeeded"
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCatalogActivation(raw, "h"); err == nil {
		t.Fatal("reload success without confirmed directory accepted")
	}
}
