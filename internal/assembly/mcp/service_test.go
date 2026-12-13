package mcp_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestAcceptedMCPRemainsSecretAndIndependentOfSource(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fixture := k8stest.NewMCPFixture(t)
	secrets := fixture.Secrets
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
	combination := environment.ResidentCombination{MCPVersion: "1"}
	refs, err := json.Marshal(environment.K8sRefs{Combination: &combination})
	if err != nil {
		t.Fatal(err)
	}
	const worker = "ctr-mcp"
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "MCP", Framework: "codex", Status: "running", K8sRefsJSON: string(refs), ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	env := &bindingEnvironment{done: make(chan struct{}, 1)}
	service = mcp.New(store, secrets, bindingRuntime{}, env)
	req := mcp.Request{Agents: []string{"codex", "omp"}, SourceIDs: []string{source.ID}}
	preview, err := service.Preview(ctx, worker, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = preview.Confirmation
	before := fixture.SourceReads(source.ID)
	if _, err := service.Apply(ctx, worker, req); err != nil {
		t.Fatal(err)
	}
	<-env.done
	if got := fixture.SourceReads(source.ID) - before; got != 1 {
		t.Fatalf("two-agent apply read private source Secret %d times, want 1", got)
	}
	state, err := store.GetMCPState(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	if state.Snapshot.Agents["codex"][0].Env["VALUE"] != mcp.Mask {
		t.Fatal("accepted DB input exposed a sensitive value")
	}
	accepted, err := secrets.ReadMCPSecret(ctx, worker, true, state.Digest)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot mcp.Snapshot
	if err := json.Unmarshal(accepted, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, agent := range req.Agents {
		entry := snapshot.Agents[agent][0]
		if entry.ID != source.ID || entry.Revision != source.Revision || entry.Env["VALUE"] != "!not-a-command" || entry.Env["EMPTY"] != "" || entry.Args[1] != "argument with spaces" {
			t.Fatalf("%s accepted input lost the committed source revision or literal values", agent)
		}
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
	after, err := secrets.ReadMCPSecret(ctx, worker, true, state.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(accepted) {
		t.Fatal("source update/delete changed accepted worker inputs")
	}
	if _, err := store.GetMCPSource(ctx, source.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("source remains readable after deletion: %v", err)
	}
	before = fixture.SourceReads(source.ID)
	if _, err := service.Apply(ctx, worker, req); !errors.Is(err, apperr.ErrNotFound) || fixture.SourceReads(source.ID) != before {
		t.Fatalf("deleted source was reusable on a later Apply: %v", err)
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

type bindingEnvironment struct {
	mu   sync.Mutex
	done chan struct{}
}

func (e *bindingEnvironment) WaitLock(context.Context, string) (func(), error) {
	e.mu.Lock()
	return func() { e.mu.Unlock(); e.done <- struct{}{} }, nil
}
func (e *bindingEnvironment) MCPFacts(context.Context, string) (mcp.Facts, error) {
	return mcp.Facts{Running: true, Agents: map[string]bool{"codex": true, "omp": true}}, nil
}
func (e *bindingEnvironment) ProjectMCP(context.Context, string) error {
	return errors.New("fixture projection unavailable")
}

type bindingRuntime struct{}

func (bindingRuntime) Call(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
	if method == "mcp/inspect" {
		return json.RawMessage(`{"ready":true,"busy":false}`), nil
	}
	return nil, errors.New("unexpected runtime call")
}

type beforeMCPAcceptance struct {
	*sqlite.Store
	before func()
}

func (s beforeMCPAcceptance) AcceptMCP(ctx context.Context, id string, state mcp.State, revision int64, selectedPublic ...string) error {
	s.before()
	return s.Store.AcceptMCP(ctx, id, state, revision, selectedPublic...)
}

func TestPublicMCPPreservesEachTargetBinding(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "bindings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	users, err := accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	user, err := users.Initialize(ctx, "consumer", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: user.ID, OwnerID: user.ID})
	source, err := store.SaveMCPSource(ctx, mcp.Source{ID: "mcp-aaaaaaaaaaaaaaaaaaaaaaaa", Name: "Shared", Enabled: true, Transport: "http", URL: "https://example.invalid/mcp", Headers: map[string]string{"Authorization": mcp.Mask}})
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.PublishResource(ctx, controlplane.PublishResource{Kind: "mcp", SourceID: source.ID, Revision: source.Revision})
	if err != nil {
		t.Fatal(err)
	}
	refs := `{"combination":{"mcpVersion":"1"}}`
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "bindings", Name: "Bindings", OwnerUserID: user.ID, Framework: "codex", Status: "running", K8sRefsJSON: refs, ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	snapshot := mcp.Snapshot{Agents: map[string][]mcp.Source{}, Owned: map[string][]string{}}
	for _, agent := range []string{"codex", "omp"} {
		bound, err := mcp.BindPublic(*version.MCP, mcp.Binding{Headers: map[string]string{"Authorization": agent + "-fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		bound.ID, bound.Revision = version.ID, version.Version
		snapshot.Agents[agent] = []mcp.Source{bound}
		snapshot.Owned[agent] = []string{version.ID}
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	secrets := k8stest.NewMCPSecrets(t)
	if err := secrets.WriteMCPSecret(ctx, "bindings", true, raw, nil); err != nil {
		t.Fatal(err)
	}
	for _, entries := range snapshot.Agents {
		entries[0].Headers = map[string]string{"Authorization": mcp.Mask}
	}
	if err := store.AcceptMCP(ctx, "bindings", mcp.State{Digest: mcp.Digest(raw), Snapshot: snapshot, Operation: mcp.Operation{ID: "initial", Status: "unknown"}}, 0); err != nil {
		t.Fatal(err)
	}
	env := &bindingEnvironment{done: make(chan struct{}, 1)}
	service := mcp.New(store, secrets, bindingRuntime{}, env)
	apply := func(req mcp.Request) {
		t.Helper()
		preview, err := service.Preview(ctx, "bindings", req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = preview.Confirmation
		if _, err := service.Apply(ctx, "bindings", req); err != nil {
			t.Fatal(err)
		}
		select {
		case <-env.done:
		case <-time.After(5 * time.Second):
			t.Fatal("MCP dispatch did not release worker")
		}
	}
	apply(mcp.Request{Agents: []string{"codex", "omp"}, SourceIDs: []string{version.ID}})
	state, err := store.GetMCPState(ctx, "bindings")
	if err != nil {
		t.Fatal(err)
	}
	raw, err = secrets.ReadMCPSecret(ctx, "bindings", true, state.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "omp"} {
		if snapshot.Agents[agent][0].Headers["Authorization"] != agent+"-fixture" {
			t.Fatalf("%s binding replaced by another Agent's binding", agent)
		}
	}
	private, err := service.Save(ctx, mcp.Source{Name: "Private", Enabled: true, Transport: "http", URL: "https://example.invalid/private-original", Headers: map[string]string{"Authorization": "private-fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	apply(mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{private.ID}})
	private.URL = "https://example.invalid/private-edit-not-applied"
	private, err = service.Save(ctx, private)
	if err != nil {
		t.Fatal(err)
	}
	publicSelection := mcp.Request{
		Agents: []string{"codex", "omp"}, SourceIDs: []string{version.ID},
		RetainSourceIDs: map[string][]string{"codex": {private.ID}},
		Bindings:        map[string]mcp.Binding{version.ID: {Headers: map[string]string{"Authorization": "codex-fixture"}}},
	}
	assertPrivate := func(wantURL string) {
		t.Helper()
		state, err := store.GetMCPState(ctx, "bindings")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := secrets.ReadMCPSecret(ctx, "bindings", true, state.Digest)
		if err != nil {
			t.Fatal(err)
		}
		var accepted mcp.Snapshot
		if err := json.Unmarshal(raw, &accepted); err != nil {
			t.Fatal(err)
		}
		entry := accepted.Agents["codex"][0]
		if entry.ID != private.ID || entry.URL != wantURL || entry.Headers["Authorization"] != "private-fixture" {
			t.Fatalf("unrelated private definition or binding changed: %+v", entry)
		}
	}
	apply(publicSelection)
	assertPrivate("https://example.invalid/private-original")
	bound, err := store.GetMCPState(ctx, "bindings")
	if err != nil {
		t.Fatal(err)
	}
	raw, err = secrets.ReadMCPSecret(ctx, "bindings", true, bound.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, agent := range publicSelection.Agents {
		entries := snapshot.Agents[agent]
		last := entries[len(entries)-1]
		if last.ID != version.ID || last.Headers["Authorization"] != "codex-fixture" {
			t.Fatalf("%s did not receive the supplied binding for the selected release", agent)
		}
	}
	added, err := service.Save(ctx, mcp.Source{Name: "Added", Enabled: true, Transport: "http", URL: "https://example.invalid/added"})
	if err != nil {
		t.Fatal(err)
	}
	apply(mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{}, UpsertSourceID: added.ID})
	assertPrivate("https://example.invalid/private-original")
	afterUpsert, err := store.GetMCPState(ctx, "bindings")
	if err != nil {
		t.Fatal(err)
	}
	got := afterUpsert.Snapshot.Agents["codex"]
	if len(got) != 3 || got[1].ID != version.ID || got[2].ID != added.ID || afterUpsert.Snapshot.Agents["omp"][0].ID != version.ID {
		t.Fatalf("upsert changed unrelated selections or did not add the requested source: %+v", afterUpsert.Snapshot.Agents)
	}
	apply(mcp.Request{Agents: []string{"codex", "omp"}, SourceIDs: []string{}, UpsertSourceID: added.ID})
	assertPrivate("https://example.invalid/private-original")
	afterBoth, err := store.GetMCPState(ctx, "bindings")
	if err != nil {
		t.Fatal(err)
	}
	codex, omp := afterBoth.Snapshot.Agents["codex"], afterBoth.Snapshot.Agents["omp"]
	if len(codex) != 3 || codex[1].ID != version.ID || codex[2].ID != added.ID || len(omp) != 2 || omp[0].ID != version.ID || omp[1].ID != added.ID {
		t.Fatalf("multi-agent upsert did not preserve each Agent's selections: %+v", afterBoth.Snapshot.Agents)
	}
	apply(mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{private.ID, version.ID}})
	assertPrivate(private.URL)
	if err := service.Delete(ctx, private.ID, private.Revision); err != nil {
		t.Fatal(err)
	}
	apply(publicSelection)
	assertPrivate(private.URL)
	apply(mcp.Request{Agents: []string{"omp"}, SourceIDs: []string{}})
	if _, err := service.Preview(ctx, "bindings", mcp.Request{Agents: []string{"omp"}, SourceIDs: []string{version.ID}}); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("new Agent borrowed another Agent's binding: %v", err)
	}
	before, err := store.GetMCPState(ctx, "bindings")
	if err != nil {
		t.Fatal(err)
	}
	req := mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{version.ID}, Bindings: map[string]mcp.Binding{version.ID: {Headers: map[string]string{"Authorization": "new-fixture"}}}}
	race := mcp.New(beforeMCPAcceptance{store, func() {
		if err := store.WithdrawPublicVersion(ctx, version.ID); err != nil {
			t.Fatal(err)
		}
	}}, secrets, bindingRuntime{}, env)
	preview, err := race.Preview(ctx, "bindings", req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = preview.Confirmation
	if _, err := race.Apply(ctx, "bindings", req); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("withdrew before acceptance but accepted a new binding: %v", err)
	}
	current, err := store.GetMCPState(ctx, "bindings")
	if err != nil || current.Digest != before.Digest || current.Revision != before.Revision {
		t.Fatalf("rejected rebind changed accepted state: %v", err)
	}
	content, err := secrets.ReadMCPSecret(ctx, "bindings", true, before.Digest)
	if err != nil || mcp.Digest(content) != before.Digest {
		t.Fatalf("rejected rebind did not restore the accepted Secret: %v", err)
	}
	apply(mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{version.ID}})
}

type workerLockEnvironment struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	done  chan string
}

func (e *workerLockEnvironment) WaitLock(_ context.Context, id string) (func(), error) {
	e.mu.Lock()
	if e.locks == nil {
		e.locks = map[string]*sync.Mutex{}
	}
	lock, ok := e.locks[id]
	if !ok {
		lock = &sync.Mutex{}
		e.locks[id] = lock
	}
	e.mu.Unlock()
	lock.Lock()
	return func() { lock.Unlock(); e.done <- id }, nil
}
func (e *workerLockEnvironment) MCPFacts(context.Context, string) (mcp.Facts, error) {
	return mcp.Facts{Running: true, Agents: map[string]bool{"codex": true, "omp": true}}, nil
}
func (e *workerLockEnvironment) ProjectMCP(context.Context, string) error {
	return errors.New("fixture projection unavailable")
}

type gatedInspectRuntime struct {
	mu          sync.Mutex
	gateID      string
	unavailable bool
	calls       map[string]int
	entered     chan struct{}
	release     chan struct{}
}

func (r *gatedInspectRuntime) Call(ctx context.Context, id, method string, _ any) (json.RawMessage, error) {
	if method != "mcp/inspect" {
		return nil, errors.New("unexpected runtime call")
	}
	r.mu.Lock()
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[id]++
	gated := id == r.gateID && r.gateID != ""
	unavailable := r.unavailable
	if gated {
		r.gateID = ""
	}
	r.mu.Unlock()
	if unavailable {
		return nil, errors.New("runtime unavailable")
	}
	if gated {
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return json.RawMessage(`{"ready":true,"busy":false}`), nil
}

func (r *gatedInspectRuntime) inspectCalls(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[id]
}

type countingMCPSecrets struct {
	mcp.Secrets
	mu           sync.Mutex
	workerWrites map[string]int
}

func (c *countingMCPSecrets) WriteMCPSecret(ctx context.Context, id string, worker bool, data, before []byte) error {
	if worker {
		c.mu.Lock()
		if c.workerWrites == nil {
			c.workerWrites = map[string]int{}
		}
		c.workerWrites[id]++
		c.mu.Unlock()
	}
	return c.Secrets.WriteMCPSecret(ctx, id, worker, data, before)
}

func TestMCPApplyInspectDoesNotBlockGlobalOperations(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mcp-lock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	secrets := &countingMCPSecrets{Secrets: k8stest.NewMCPSecrets(t)}
	env := &workerLockEnvironment{done: make(chan string, 4)}
	runtime := &gatedInspectRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	service := mcp.New(store, secrets, runtime, env)

	refs := `{"combination":{"mcpVersion":"1"}}`
	for _, worker := range []string{"ctr-worker-a", "ctr-worker-b"} {
		if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: worker, Framework: "codex", Status: "running", K8sRefsJSON: refs, ConfigJSON: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	srcA, err := service.Save(ctx, mcp.Source{Name: "src-a", Enabled: true, Transport: "http", URL: "https://example.invalid/a"})
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := service.Save(ctx, mcp.Source{Name: "src-b", Enabled: true, Transport: "http", URL: "https://example.invalid/b"})
	if err != nil {
		t.Fatal(err)
	}
	srcDel, err := service.Save(ctx, mcp.Source{Name: "src-del", Enabled: true, Transport: "http", URL: "https://example.invalid/del"})
	if err != nil {
		t.Fatal(err)
	}

	// Pure request shape errors must return ErrInvalid before calling mcp/inspect, even when runtime is unavailable.
	runtime.mu.Lock()
	runtime.unavailable = true
	runtime.mu.Unlock()
	for _, invalid := range []mcp.Request{
		{Agents: []string{"codex"}, SourceIDs: []string{srcA.ID, srcA.ID}},
		{Agents: []string{"codex"}, SourceIDs: []string{srcA.ID}, UpsertSourceID: srcA.ID},
		{Agents: []string{"codex"}, SourceIDs: []string{}, UpsertSourceID: srcA.ID, Bindings: map[string]mcp.Binding{srcA.ID: {}}},
		{Agents: []string{"codex"}, SourceIDs: []string{}, UpsertSourceID: "public-000000000000000000000001"},
	} {
		if _, err := service.Apply(ctx, "ctr-worker-a", invalid); !errors.Is(err, apperr.ErrInvalid) {
			t.Fatalf("invalid Apply %+v = %v, want ErrInvalid", invalid, err)
		}
		if got := <-env.done; got != "ctr-worker-a" {
			t.Fatalf("expected invalid Apply unlock for ctr-worker-a, got %s", got)
		}
	}
	if got := runtime.inspectCalls("ctr-worker-a"); got != 0 {
		t.Fatalf("invalid Apply requests called mcp/inspect %d times, want 0", got)
	}
	runtime.mu.Lock()
	runtime.unavailable = false
	runtime.mu.Unlock()

	reqA := mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{srcA.ID}}
	prevA, err := service.Preview(ctx, "ctr-worker-a", reqA)
	if err != nil {
		t.Fatal(err)
	}
	reqA.Confirmation = prevA.Confirmation

	reqB := mcp.Request{Agents: []string{"codex"}, SourceIDs: []string{srcB.ID}}
	prevB, err := service.Preview(ctx, "ctr-worker-b", reqB)
	if err != nil {
		t.Fatal(err)
	}
	reqB.Confirmation = prevB.Confirmation

	runtime.mu.Lock()
	runtime.gateID = "ctr-worker-a"
	runtime.mu.Unlock()

	applyAErr := make(chan error, 1)
	go func() {
		_, err := service.Apply(ctx, "ctr-worker-a", reqA)
		applyAErr <- err
	}()
	select {
	case <-runtime.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker A did not reach mcp/inspect")
	}

	// A concurrent Apply targeting the same worker A must serialize behind A1's per-worker lock before mcp/inspect.
	applyA2Err := make(chan error, 1)
	go func() {
		_, err := service.Apply(ctx, "ctr-worker-a", reqA)
		applyA2Err <- err
	}()

	// While worker A is blocked inside mcp/inspect, unrelated Save, Delete, and worker B Apply must not block.
	concurrentDone := make(chan error, 1)
	go func() {
		if _, err := service.Save(ctx, mcp.Source{Name: "unrelated", Enabled: true, Transport: "http", URL: "https://example.invalid/unrelated"}); err != nil {
			concurrentDone <- err
			return
		}
		if err := service.Delete(ctx, srcDel.ID, srcDel.Revision); err != nil {
			concurrentDone <- err
			return
		}
		if _, err := service.Apply(ctx, "ctr-worker-b", reqB); err != nil {
			concurrentDone <- err
			return
		}
		srcA.URL = "https://example.invalid/a-v2"
		if _, err := service.Save(ctx, srcA); err != nil {
			concurrentDone <- err
			return
		}
		concurrentDone <- nil
	}()
	select {
	case err := <-concurrentDone:
		if err != nil {
			t.Fatalf("concurrent operations while worker A blocked in mcp/inspect failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(runtime.release)
		t.Fatal("worker A mcp/inspect blocked concurrent Save, Delete, or worker B Apply")
	}
	select {
	case got := <-env.done:
		if got != "ctr-worker-b" {
			t.Fatalf("expected worker B dispatch completion, got %s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker B dispatch did not finish")
	}
	select {
	case err := <-applyA2Err:
		t.Fatalf("same-worker A2 returned early while A1 held worker lock: %v", err)
	default:
	}
	if got := runtime.inspectCalls("ctr-worker-a"); got != 2 {
		// 1 from initial Preview(reqA) + 1 from A1; A2 must still be blocked on WaitLock before mcp/inspect.
		t.Fatalf("worker A inspect count while A1 blocked = %d, want 2", got)
	}

	close(runtime.release)
	for i, ch := range []chan error{applyAErr, applyA2Err} {
		select {
		case err := <-ch:
			if !errors.Is(err, apperr.ErrConfirmationExpired) {
				t.Fatalf("worker A Apply #%d after source modification = %v, want ErrConfirmationExpired", i+1, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("worker A Apply #%d did not return after mcp/inspect unblocked", i+1)
		}
	}
	if got := runtime.inspectCalls("ctr-worker-a"); got != 3 {
		t.Fatalf("worker A inspect count after A2 ran = %d, want 3", got)
	}

	secrets.mu.Lock()
	writesA := secrets.workerWrites["ctr-worker-a"]
	secrets.mu.Unlock()
	if writesA != 0 {
		t.Fatalf("expired worker A Apply wrote worker Secret %d times, want 0", writesA)
	}
	stateA, err := store.GetMCPState(ctx, "ctr-worker-a")
	if err != nil || stateA.Revision != 0 || stateA.Digest != "" {
		t.Fatalf("expired worker A Apply mutated DB state: %+v err=%v", stateA, err)
	}
	stateB, err := store.GetMCPState(ctx, "ctr-worker-b")
	if err != nil || stateB.Revision != 1 {
		t.Fatalf("worker B Apply did not persist state: %+v err=%v", stateB, err)
	}
}
