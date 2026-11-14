package environment

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
)

type residentFactSource interface {
	CollectResidentFacts(context.Context, string, ObjectRefs, bool, *ResourceFacts) (ResourceFacts, error)
}

// CollectFacts is a read-only cluster operation followed by a record-only write.
// It neither adopts the old supply mode nor grants permission to replace a Pod.
func (c *Service) CollectFacts(ctx context.Context, id string, external *ResourceFacts) (K8sRefs, error) {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return K8sRefs{}, err
	}
	var saved K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &saved); err != nil {
			return saved, fmt.Errorf("stored refs: %w", err)
		}
	}
	if saved.Combination != nil {
		return saved, fmt.Errorf("already switched to a fixed combination: %w", apperr.ErrConflict)
	}
	source, ok := c.operator.(residentFactSource)
	if !ok {
		return saved, ErrOperatorUnavailable
	}
	refs := refsFromStoredOrID(container, c.namespace())
	if external == nil && saved.LegacyFacts != nil {
		external = &ResourceFacts{Refs: refs, Image: saved.LegacyFacts.Image, Evidence: "saved-record:" + saved.LegacyFacts.Evidence}
	}
	facts, err := source.CollectResidentFacts(ctx, id, refs, container.Status == "released", external)
	if err != nil {
		return saved, err
	}
	saved = storageRefsFromK8s(facts.Refs, true)
	saved.Source = "verified-legacy"
	saved.LegacyFacts = &ResidentFacts{Image: facts.Image, Evidence: facts.Evidence}
	if err := c.store.SetK8sRefs(ctx, id, saved); err != nil {
		return saved, err
	}
	c.AuditFor(ctx, "container.facts.collected", "container:"+id, map[string]any{"image": facts.Image, "evidence": facts.Evidence})
	return saved, nil
}
