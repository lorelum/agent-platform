package httpapi

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func createHTTPFixtureContainer(store *sqlite.Store, ctx context.Context, c *environment.Container) error {
	if c.Framework == "codex" {
		candidate, err := store.GetResidentCandidate(ctx)
		if err != nil {
			return err
		}
		var refs environment.K8sRefs
		if c.K8sRefsJSON != "" {
			if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
				return err
			}
		} else {
			defaults := k8s.DefaultRefs("agents", c.ID)
			refs = environment.K8sRefs{Deployment: defaults.Deployment, Service: defaults.Service, ConfigMap: defaults.ConfigMap, VolumeClaims: defaults.VolumeClaims, IdentitySecret: defaults.IdentitySecret, SecretRefs: []string{defaults.Secret}}
		}
		refs.Combination = &candidate
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		c.K8sRefsJSON = string(raw)
	}
	return registerHTTPFixtureContainer(store, ctx, c)
}

func registerHTTPFixtureContainer(store *sqlite.Store, ctx context.Context, c *environment.Container) error {
	return store.CreateContainer(ctx, &controlplane.RegisterEnvironmentInput{Container: *c})
}
