package resident

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/paseo"
	"github.com/lorelum/agent-platform/internal/storage"
)

// preparedConfig combines native preparation with platform-owned desired bytes.
// A bound profile failure must not fall back to native defaults.
func (c *Creator) preparedConfig(ctx context.Context, container storage.Container, agents map[string]storage.ResidentImage) (k8s.ConfigProjection, error) {
	_, hasCodex := agents[codex.Framework]
	_, hasOMP := agents["omp"]
	var catalogData *string
	if hasCodex && container.CatalogProfileID != "" {
		profile, err := c.store.GetCatalogProfile(ctx, container.CatalogProfileID)
		if err != nil {
			return k8s.ConfigProjection{}, fmt.Errorf("load catalog profile %s: %w", container.CatalogProfileID, err)
		}
		// Recheck stored framework facts: profiles can change after binding.
		if err := checkCatalogFramework(container.Framework, profile); err != nil {
			return k8s.ConfigProjection{}, err
		}
		catalogData = &profile.DataJSON
	}
	var prepared codex.Config
	if hasCodex {
		var err error
		prepared, err = codex.PrepareConfig(catalogData)
		if err != nil {
			return k8s.ConfigProjection{}, fmt.Errorf("prepare catalog profile %s: %w", container.CatalogProfileID, err)
		}
	}
	paseoConfig := paseo.DefaultConfig()
	var defaults map[string]json.RawMessage
	if err := json.Unmarshal([]byte(paseoConfig), &defaults); err != nil {
		return k8s.ConfigProjection{}, fmt.Errorf("parse default Paseo config: %w", err)
	}
	// These are first-start defaults, not edits to the user's persisted Paseo config.
	defaults["agents"] = json.RawMessage(fmt.Sprintf(`{"providers":{"codex":{"enabled":%t},"omp":{"enabled":%t},"copilot":{"enabled":false},"claude":{"enabled":false}}}`, hasCodex, hasOMP))
	encoded, err := json.Marshal(defaults)
	if err != nil {
		return k8s.ConfigProjection{}, fmt.Errorf("prepare Paseo providers: %w", err)
	}
	paseoConfig = string(encoded)
	if c.cfg != nil && c.cfg.PaseoExposureEnabled {
		if id := containerIDHexRe.FindStringSubmatch(container.ID); id != nil {
			paseoConfig, err = paseo.WithHostnames(paseoConfig, []string{"localhost", PaseoHostnamePrefix + id[1] + "." + c.cfg.PaseoDomainSuffix})
			if err != nil {
				return k8s.ConfigProjection{}, fmt.Errorf("paseo hostnames: %w", err)
			}
		}
	}
	return k8s.ConfigProjection{
		ConfigTOML:        prepared.ConfigTOML,
		ModelCatalogJSON:  prepared.ModelCatalogJSON,
		PaseoConfigJSON:   paseoConfig,
		DesiredConfigJSON: container.ConfigJSON,
	}, nil
}
