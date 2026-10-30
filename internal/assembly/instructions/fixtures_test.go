package instructions_test

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	. "github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"path/filepath"
	"sync"
	"testing"
)

type runtimeSlot struct{ current Runtime }

func (r *runtimeSlot) Call(ctx context.Context, id, method string, p any) (json.RawMessage, error) {
	return r.current.Call(ctx, id, method, p)
}

type testOperationLock struct{ mu sync.Mutex }

func (l *testOperationLock) TryLock(_ string) (func(), bool) {
	if !l.mu.TryLock() {
		return nil, false
	}
	return l.mu.Unlock, true
}
func (l *testOperationLock) lock() func() { l.mu.Lock(); return l.mu.Unlock }

type testFacts struct{ store *sqlite.Store }

func (testFacts) InvalidState() error { return environment.ErrInvalidState }
func (f testFacts) GetInstructionFacts(ctx context.Context, id string) (ContentFacts, error) {
	c, err := f.store.GetContainer(ctx, id)
	if err != nil {
		return ContentFacts{}, err
	}
	var refs environment.K8sRefs
	valid := json.Unmarshal([]byte(c.K8sRefsJSON), &refs) == nil
	agents := map[string]bool{}
	if refs.Combination != nil {
		for name, v := range refs.Combination.Agents {
			agents[name] = v.Repository != ""
		}
	}
	return ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, Valid: valid, Agents: agents}, nil
}
func newTestApplication(s *sqlite.Store) (*Application, *runtimeSlot, *testOperationLock) {
	runtime := &runtimeSlot{}
	lock := &testOperationLock{}
	return NewApplication(s, runtime, testFacts{s}, lock, nil), runtime, lock
}
func openLifecycleStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.SetResidentCandidate(context.Background(), fixtureCombination()); err != nil {
		t.Fatal(err)
	}
	return s
}
func fixtureCombination() environment.ResidentCombination {
	return environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}}}
}

func seedSkillsWorker(t *testing.T, store *sqlite.Store, id string, _ any) {
	t.Helper()
	combination := fixtureCombination()
	raw, err := json.Marshal(environment.K8sRefs{Complete: true, Combination: &combination, VolumeClaims: map[string]string{"worker-content": "original-content"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateContainer(context.Background(), &controlplane.RegisterEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", Status: "running", K8sRefsJSON: string(raw), ConfigJSON: "{}"}}); err != nil {
		t.Fatal(err)
	}
}

type instructionInspection struct {
	Busy    bool                `json:"busy"`
	Layout  string              `json:"layout"`
	Warning string              `json:"warning"`
	Receipt *instructionReceipt `json:"receipt"`
}
type instructionReceipt struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}
type instructionApply struct {
	Agent            string `json:"agent"`
	Content          string `json:"content"`
	Clear            bool   `json:"clear"`
	Reload           bool   `json:"reload"`
	Digest           string `json:"digest"`
	Layout           string `json:"layout"`
	InitializationID string `json:"initializationId,omitempty"`
}
type instructionResult struct {
	File     string              `json:"file"`
	Reason   string              `json:"reason"`
	Native   json.RawMessage     `json:"native"`
	Receipt  *instructionReceipt `json:"receipt"`
	Adoption string              `json:"adoption"`
}
