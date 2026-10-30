package skills_test

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	. "github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
	"path/filepath"
	"sync"
	"testing"
)

type runtimeSlot struct{ current SkillsRuntime }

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
func (f testFacts) GetContentFacts(ctx context.Context, id string) (ContentFacts, error) {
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
	return ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, Valid: valid, Agents: agents, SharedContent: refs.VolumeClaims["worker-content"] != "", ContentPending: refs.WorkerContentPending}, nil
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
