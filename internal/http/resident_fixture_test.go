package http

import (
	"context"
	"encoding/json"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

func createHTTPFixtureContainer(store *storage.Store, ctx context.Context, c *storage.Container) error {
	if c.Framework == "codex" {
		candidate, err := store.GetResidentCandidate(ctx)
		if err != nil {
			return err
		}
		var refs storage.K8sRefs
		if c.K8sRefsJSON != "" {
			if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
				return err
			}
		} else {
			defaults := k8s.DefaultRefs("agents", c.ID)
			refs = storage.K8sRefs{Deployment: defaults.Deployment, Service: defaults.Service, ConfigMap: defaults.ConfigMap, VolumeClaims: defaults.VolumeClaims, IdentitySecret: defaults.IdentitySecret, SecretRefs: []string{defaults.Secret}}
		}
		refs.Combination = &candidate
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		c.K8sRefsJSON = string(raw)
	}
	return store.CreateContainer(ctx, c)
}
