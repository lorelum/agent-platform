package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"regexp"

	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

// preparedConfig combines native preparation with platform-owned desired bytes.
// Missing accepted catalog bytes never fall back to mutable sources or defaults.
func (c *Creator) preparedConfig(ctx context.Context, container environment.Container, agents map[string]environment.ResidentImage) (environment.ConfigProjection, error) {
	_, hasCodex := agents[codex.Framework]
	_, hasOMP := agents["omp"]
	var prepared codex.Config
	if hasCodex {
		var err error
		if container.CatalogSnapshotJSON == "" {
			return environment.ConfigProjection{}, fmt.Errorf("accepted catalog missing; explicit migration required: %w", apperr.ErrConflict)
		}
		err = json.Unmarshal([]byte(container.CatalogSnapshotJSON), &prepared)
		if err == nil && (prepared.ConfigTOML == "" || prepared.ModelCatalogJSON == "") {
			err = fmt.Errorf("accepted catalog incomplete: %w", apperr.ErrConflict)
		}
		if err != nil {
			return environment.ConfigProjection{}, err
		}
	}
	paseoConfig := paseo.DefaultConfig()
	var defaults map[string]json.RawMessage
	if err := json.Unmarshal([]byte(paseoConfig), &defaults); err != nil {
		return environment.ConfigProjection{}, fmt.Errorf("parse default Paseo config: %w", err)
	}
	// These are first-start defaults, not edits to the user's persisted Paseo config.
	defaults["agents"] = json.RawMessage(fmt.Sprintf(`{"providers":{"codex":{"enabled":%t},"omp":{"enabled":%t},"copilot":{"enabled":false},"claude":{"enabled":false}}}`, hasCodex, hasOMP))
	encoded, err := json.Marshal(defaults)
	if err != nil {
		return environment.ConfigProjection{}, fmt.Errorf("prepare Paseo providers: %w", err)
	}
	paseoConfig = string(encoded)
	if c.paseoExposureEnabled {
		if id := projectionContainerID.FindStringSubmatch(container.ID); id != nil {
			paseoConfig, err = paseo.WithHostnames(paseoConfig, []string{"localhost", environment.PaseoHostnamePrefix + id[1] + "." + c.paseoDomainSuffix})
			if err != nil {
				return environment.ConfigProjection{}, fmt.Errorf("paseo hostnames: %w", err)
			}
		}
	}
	return environment.ConfigProjection{
		ConfigTOML:        prepared.ConfigTOML,
		ModelCatalogJSON:  prepared.ModelCatalogJSON,
		PaseoConfigJSON:   paseoConfig,
		DesiredConfigJSON: container.ConfigJSON,
	}, nil
}

var projectionContainerID = regexp.MustCompile(`^ctr-([0-9a-f]{12})$`)

func (c *Creator) PrepareProjection(ctx context.Context, container environment.Container, agents map[string]environment.ResidentImage) (environment.ConfigProjection, *environment.OMPProjection, string, error) {
	projection, err := c.preparedConfig(ctx, container, agents)
	if err != nil {
		return environment.ConfigProjection{}, nil, "", err
	}
	var omp *environment.OMPProjection
	if _, selected := agents["omp"]; selected {
		omp, err = c.agentconfig.OMPProjection(ctx, container.ID)
		if err != nil {
			return environment.ConfigProjection{}, nil, "", err
		}
		if source, ok := c.store.(customOMPSource); ok {
			bundles, err := source.CustomOMPBundles(ctx, container.ID)
			if err != nil {
				return environment.ConfigProjection{}, nil, "", err
			}
			if len(bundles) > 0 {
				encoded, err := json.Marshal(bundles)
				if err != nil {
					return environment.ConfigProjection{}, nil, "", fmt.Errorf("encode custom OMP projection: %w", err)
				}
				projection.CustomOMPJSON = string(encoded)
			}
		}
	}
	if c.mcp != nil {
		projection.MCPDigest, err = c.mcp.AcceptedDigest(ctx, container.ID)
		if err != nil {
			return environment.ConfigProjection{}, nil, "", err
		}
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
			return environment.ConfigProjection{}, nil, "", fmt.Errorf("read Lark delivery layout: %w", err)
		}
	}
	if refs.Combination != nil && refs.Combination.LarkVersion != "" && refs.LarkDeliveryVersion == "1" {
		if c.lark == nil {
			return environment.ConfigProjection{}, nil, "", connections.ErrLarkUnavailable
		}
		if _, err := c.lark.Project(ctx, container.ID); err != nil {
			return environment.ConfigProjection{}, nil, "", err
		}
	}
	secret, err := connections.SelectedSecret(ctx, c.store, container.ID)
	if err != nil {
		return environment.ConfigProjection{}, nil, "", err
	}
	return projection, omp, secret, nil
}

type customOMPSource interface {
	CustomOMPBundles(context.Context, string) ([]agentconfig.CustomOMPBundle, error)
}
