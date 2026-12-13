package skills_test

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"testing"
)

type runtimeSlot struct{ current SkillsRuntime }

func (r *runtimeSlot) Call(ctx context.Context, id, method string, p any) (json.RawMessage, error) {
	return r.current.Call(ctx, id, method, p)
}

func newTestApplication(s *sqlite.Store) (*Application, *runtimeSlot, *environment.Service) {
	runtime := &runtimeSlot{}
	lifecycle := environment.NewService(s, nil, nil, nil, nil, nil)
	return NewApplication(s, runtime, usecase.ContentFacts{Environment: lifecycle}, lifecycle, nil), runtime, lifecycle
}
func openLifecycleStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, _ := sqlitetest.New(t)
	if err := s.SetResidentCandidate(context.Background(), fixtureCombination()); err != nil {
		t.Fatal(err)
	}
	return s
}
func fixtureCombination() environment.ResidentCombination {
	return environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}}}
}
