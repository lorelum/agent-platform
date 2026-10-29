package storage

import (
	"context"
	"fmt"
)

// SettleWorkerContent is called only after Kubernetes confirms the target template
// and its original PVC. It never changes other role recovery semantics.
func (s *Store) SettleWorkerContent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE containers SET k8s_refs_json=json_remove(k8s_refs_json,'$.workerContentPending') WHERE id=? AND json_extract(k8s_refs_json,'$.workerContentPending')=1`, id)
	if err != nil {
		return fmt.Errorf("settle shared content role: %w", err)
	}
	return nil
}
