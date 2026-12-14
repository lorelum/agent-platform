package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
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
		refs.LarkDeliveryVersion = "1"
		raw, err := json.Marshal(refs)
		if err != nil {
			return err
		}
		c.K8sRefsJSON = string(raw)
	}
	return registerHTTPFixtureContainer(store, ctx, c)
}

func registerHTTPFixtureContainer(store *sqlite.Store, ctx context.Context, c *environment.Container) error {
	if c.OwnerUserID == "" {
		c.OwnerUserID = accounts.OwnerID(ctx)
		if c.OwnerUserID == "" {
			admin, err := store.Administrator(ctx)
			if errors.Is(err, apperr.ErrNotFound) {
				users, e := accounts.NewWithMinCostForTest(store)
				if e != nil {
					return e
				}
				admin, err = users.Initialize(ctx, "operator", fixturePassword)
			}
			if err != nil {
				return err
			}
			c.OwnerUserID = admin.ID
		}
	}
	if c.Framework == "codex" && c.CatalogSnapshotJSON == "" {
		if c.CatalogProfileID != "" {
			profile, err := store.GetCatalogProfile(ctx, c.CatalogProfileID)
			if err != nil {
				return err
			}
			snapshot, err := agentconfig.AcceptCatalogData(profile.DataJSON)
			if err != nil {
				return err
			}
			c.CatalogSnapshotJSON = snapshot
		} else {
			snapshot, err := json.Marshal(codex.DefaultConfig())
			if err != nil {
				return err
			}
			c.CatalogSnapshotJSON = string(snapshot)
		}
	}
	return store.RegisterEnvironment(ctx, c)
}
