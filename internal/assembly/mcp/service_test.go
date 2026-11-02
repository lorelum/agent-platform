package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestAcceptedMCPRemainsSecretAndIndependentOfSource(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	secrets := k8stest.NewMCPSecrets(t)
	service := mcp.New(store, secrets, nil, nil)
	source, err := service.Save(ctx, mcp.Source{Name: "fixture", Enabled: true, Transport: "stdio", Command: "npx", Args: []string{"--", "argument with spaces", ""}, Env: map[string]string{"VALUE": "!not-a-command", "EMPTY": "", "REFERENCE": "${NOT_EXPANDED}"}, CWD: "/workspace"})
	if err != nil {
		t.Fatal(err)
	}
	if source.Env["VALUE"] != mcp.Mask || source.Env["EMPTY"] != mcp.Mask {
		t.Fatal("source response exposed sensitive values")
	}
	source.Name = "renamed"
	source, err = service.Save(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	exactBytes, err := secrets.ReadMCPSecret(ctx, source.ID, false, source.SecretDigest)
	if err != nil {
		t.Fatal(err)
	}
	var exact mcp.Source
	if err := json.Unmarshal(exactBytes, &exact); err != nil {
		t.Fatal(err)
	}
	if exact.Env["VALUE"] != "!not-a-command" || exact.Env["EMPTY"] != "" || exact.Env["REFERENCE"] != "${NOT_EXPANDED}" {
		t.Fatal("masked edit changed saved literal values")
	}
	pending := exact
	pending.Revision++
	pending.Env = map[string]string{"VALUE": "uncommitted-fixture"}
	pendingBytes, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	// A crash can leave Secret publication ahead of the DB acceptance.
	if err := secrets.WriteMCPSecret(ctx, source.ID, false, pendingBytes, exactBytes); err != nil {
		t.Fatal(err)
	}
	service = mcp.New(store, secrets, nil, nil)

	initial, err := service.PrepareInitial(ctx, "ctr-mcp", []mcp.Selection{{SourceID: source.ID, Agents: []string{"codex", "omp"}}}, []string{"codex", "omp"})
	if err != nil {
		t.Fatal(err)
	}
	if initial.Snapshot.Agents["codex"][0].Env["VALUE"] != mcp.Mask {
		t.Fatal("accepted DB input exposed a sensitive value")
	}
	accepted, err := secrets.ReadMCPSecret(ctx, "ctr-mcp", true, initial.Digest)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot mcp.Snapshot
	if err := json.Unmarshal(accepted, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Agents["codex"][0].Env["EMPTY"] != "" || snapshot.Agents["omp"][0].Args[1] != "argument with spaces" {
		t.Fatal("accepted input lost literal values or argument boundaries")
	}
	if err := secrets.CreateMCPSecret(ctx, "ctr-mcp", []byte("different")); err == nil {
		t.Fatal("initial preparation overwrote an existing instance Secret")
	}
	snapshot.Agents["codex"][0].Env = map[string]string{"VALUE": "uncommitted-worker-fixture"}
	pendingBytes, err = json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.WriteMCPSecret(ctx, "ctr-mcp", true, pendingBytes, accepted); err != nil {
		t.Fatal(err)
	}

	source.Enabled = false
	source.Env = map[string]string{"VALUE": "changed-fixture"}
	updated, err := service.Save(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Save(ctx, source); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	if err := service.Delete(ctx, source.ID, updated.Revision); err != nil {
		t.Fatal(err)
	}
	after, err := secrets.ReadMCPSecret(ctx, "ctr-mcp", true, initial.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(accepted) {
		t.Fatal("source update/delete changed accepted worker inputs")
	}
	if _, err := store.GetMCPSource(ctx, source.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("source remains readable after deletion: %v", err)
	}
}

func TestMCPAcceptanceRejectsStaleWorkerRevision(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	combination := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}}, MCPVersion: "1"}
	if err := store.SetResidentCandidate(ctx, combination); err != nil {
		t.Fatal(err)
	}
	refs, err := json.Marshal(environment.K8sRefs{Complete: true, Combination: &combination})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-mcp", Name: "MCP", Framework: "codex", Status: "running", K8sRefsJSON: string(refs), ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	worker, err := store.GetContainer(ctx, "ctr-mcp")
	if err != nil {
		t.Fatal(err)
	}
	state := mcp.State{Digest: "accepted-fixture", Snapshot: mcp.Snapshot{Agents: map[string][]mcp.Source{}, Owned: map[string][]string{}}, Operation: mcp.Operation{ID: "operation", Status: "accepted"}}
	if err := store.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision+1); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale runtime acceptance: %v", err)
	}
	if err := store.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale MCP revision accepted: %v", err)
	}
	if err := store.RecoverMCPOperations(ctx); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.GetMCPState(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Operation.Status != "unknown" || recovered.Digest != state.Digest {
		t.Fatal("restart did not preserve accepted inputs and mark an unconfirmed operation unknown")
	}
}
