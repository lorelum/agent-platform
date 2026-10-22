package resident

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

func fixtureCombination() storage.ResidentCombination {
	return storage.ResidentCombination{
		Base:   storage.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		Agents: map[string]storage.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}},
	}
}

// Existing lifecycle tests create records directly to select a lifecycle state;
// production creation fixes this target inside CreateContainerIdempotent.
func createFixtureContainer(store *storage.Store, ctx context.Context, c *storage.Container) error {
	if c.Framework == "codex" {
		var refs storage.K8sRefs
		if c.K8sRefsJSON != "" {
			if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
				return err
			}
		} else {
			defaults := k8s.DefaultRefs("agents", c.ID)
			refs = storageRefsFromK8s(defaults, false)
		}
		combination := fixtureCombination()
		refs.Combination = &combination
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		c.K8sRefsJSON = string(raw)
	}
	return store.CreateContainer(ctx, c)
}

func fixtureTargetJSON(t *testing.T) string {
	t.Helper()
	combination := fixtureCombination()
	raw, err := json.Marshal(storage.K8sRefs{Combination: &combination})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
