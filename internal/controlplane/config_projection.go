package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"regexp"

	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

// preparedConfig combines native preparation with platform-owned desired bytes.
// A bound profile failure must not fall back to native defaults.
func (c *Creator) preparedConfig(ctx context.Context, container environment.Container, agents map[string]environment.ResidentImage) (environment.ConfigProjection, error) {
	_, hasCodex := agents[codex.Framework]
	_, hasOMP := agents["omp"]
	var prepared codex.Config
	if hasCodex {
		var err error
		prepared, err = c.codex.PrepareCodex(ctx, container.Framework, container.CatalogProfileID)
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
	}
	if c.mcp != nil {
		projection.MCPDigest, err = c.mcp.AcceptedDigest(ctx, container.ID)
		if err != nil {
			return environment.ConfigProjection{}, nil, "", err
		}
	}
	if c.lark != nil {
		selected, err := c.lark.Selected(ctx, container.ID)
		if err != nil {
			return environment.ConfigProjection{}, nil, "", err
		}
		if selected.ID != "" {
			projection.LarkConfigID, projection.LarkAppID, projection.LarkBrand = selected.ID, selected.AppID, selected.Brand
			projection.LarkSecret = selected.ID + "-app"
		}
	}
	secret, err := connections.SelectedSecret(ctx, c.store, container.ID)
	if err != nil {
		return environment.ConfigProjection{}, nil, "", err
	}
	return projection, omp, secret, nil
}
