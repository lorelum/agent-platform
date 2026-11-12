package controlplane_test

import (
	"context"
	"encoding/json"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/environment"
)

func fixtureCombination() environment.ResidentCombination {
	return environment.ResidentCombination{
		Base:        environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		Agents:      map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}},
		GHVersion:   "2.97.0",
		LarkVersion: "1.0.99",
	}
}

// Existing lifecycle tests create records directly to select a lifecycle state;
// production creation fixes this target inside CreateContainerIdempotent.
func createFixtureContainer(store *sqlite.Store, ctx context.Context, c *environment.Container) error {
	if c.Framework == "codex" {
		var refs environment.K8sRefs
		if c.K8sRefsJSON != "" {
			if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
				return err
			}
		} else {
			defaults := k8s.DefaultRefs("agents", c.ID)
			refs = environment.K8sRefs{
				Deployment: defaults.Deployment, Service: defaults.Service,
				ConfigMap: defaults.ConfigMap, VolumeClaims: defaults.VolumeClaims,
				IdentitySecret: defaults.IdentitySecret, Source: "provisioned",
			}
			if defaults.Secret != "" {
				refs.SecretRefs = []string{defaults.Secret}
			}
		}
		combination := fixtureCombination()
		refs.Combination = &combination
		refs.LarkDeliveryVersion = "1"
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		c.K8sRefsJSON = string(raw)
	}
	return store.RegisterEnvironment(ctx, c)
}

func fixtureTargetJSON(t *testing.T) string {
	t.Helper()
	combination := fixtureCombination()
	raw, err := json.Marshal(environment.K8sRefs{Combination: &combination, LarkDeliveryVersion: "1"})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
