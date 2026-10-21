package resident

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

type residentFactSource interface {
	CollectResidentFacts(context.Context, string, k8s.ObjectRefs, bool, *k8s.ResidentFacts) (k8s.ResidentFacts, error)
}

// CollectFacts is a read-only cluster operation followed by a record-only write.
// It neither adopts the old supply mode nor grants permission to replace a Pod.
func (c *Creator) CollectFacts(ctx context.Context, id string, external *k8s.ResidentFacts) (storage.K8sRefs, error) {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.K8sRefs{}, err
	}
	var saved storage.K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &saved); err != nil {
			return saved, fmt.Errorf("stored refs: %w", err)
		}
	}
	if saved.Combination != nil {
		return saved, fmt.Errorf("already switched to a fixed combination: %w", storage.ErrConflict)
	}
	source, ok := c.operator.(residentFactSource)
	if !ok {
		return saved, ErrOperatorUnavailable
	}
	refs := refsFromStoredOrID(container, c.namespace())
	if external == nil && saved.LegacyFacts != nil {
		external = &k8s.ResidentFacts{Refs: refs, Image: saved.LegacyFacts.Image, Evidence: "saved-record:" + saved.LegacyFacts.Evidence}
	}
	facts, err := source.CollectResidentFacts(ctx, id, refs, container.Status == "released", external)
	if err != nil {
		return saved, err
	}
	saved = storageRefsFromK8s(facts.Refs, true)
	saved.Source = "verified-legacy"
	saved.LegacyFacts = &storage.ResidentFacts{Image: facts.Image, Evidence: facts.Evidence}
	if err := c.store.SetK8sRefs(ctx, id, saved); err != nil {
		return saved, err
	}
	c.audit("container.facts.collected", "container:"+id, map[string]any{"image": facts.Image, "evidence": facts.Evidence})
	return saved, nil
}

// UpdateCombination serializes admission with lifecycle changes. Acceptance
// persists the target before any cluster mutation; reconcile can finish it after
// a process interruption, and replay never resolves the candidate again.
func (c *Creator) UpdateCombination(ctx context.Context, id, key string, revision int64, maintenance bool) (storage.Container, bool, error) {
	unlock := c.ops.lock(id)
	defer unlock()
	container, replay, err := c.store.AcceptResidentUpdate(ctx, id, key, revision, maintenance)
	if err != nil {
		return container, replay, err
	}
	c.audit("container.runtime-update.accepted", "container:"+id, map[string]any{"maintenance": maintenance, "replay": replay, "revision": container.DesiredRevision})
	return container, replay, nil
}
