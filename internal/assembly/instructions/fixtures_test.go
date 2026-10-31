package instructions_test

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	. "github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"path/filepath"
	"testing"
)

type runtimeSlot struct{ current Runtime }

func (r *runtimeSlot) Call(ctx context.Context, id, method string, p any) (json.RawMessage, error) {
	return r.current.Call(ctx, id, method, p)
}

func newTestApplication(s *sqlite.Store) (*Application, *runtimeSlot, *environment.Service) {
	runtime := &runtimeSlot{}
	lifecycle := environment.NewService(s, nil, nil, nil, nil, nil)
	return NewApplication(s, runtime, controlplane.ContentFacts{Environment: lifecycle}, lifecycle, nil), runtime, lifecycle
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
