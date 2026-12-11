package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lorelum/agent-platform/internal/execution"
	"github.com/lorelum/agent-platform/internal/execution/environment"
)

type idleExecutionStore struct {
	Repository
	passes int
}

func (s *idleExecutionStore) ListExecutionWork(context.Context) ([]execution.Execution, error) {
	s.passes++
	return nil, nil
}

type orphanScanCounter struct {
	execution.ExecutionOperator
	pods, secrets int
}

func (k *orphanScanCounter) ListExecutionPods(context.Context) (map[string]string, error) {
	k.pods++
	return nil, nil
}

func (k *orphanScanCounter) ListExecutionSecrets(context.Context) (map[string]string, error) {
	k.secrets++
	return nil, nil
}

type idleGateway struct{ executionGateway }

func TestIdleOrphanScanCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store, kube := &idleExecutionStore{}, &orphanScanCounter{}
		svc := &Service{store: store, kube: kube, environments: &environment.Service{}, gateway: idleGateway{}, cpImage: "collector"}
		go svc.RunReconcile(ctx)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if store.passes != 6 || kube.pods != 1 || kube.secrets != 1 {
			t.Fatalf("after 5s: %d work checks, %d Pod and %d Secret scans", store.passes, kube.pods, kube.secrets)
		}
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if kube.pods != 2 || kube.secrets != 2 {
			t.Fatalf("after 30s: %d Pod and %d Secret scans", kube.pods, kube.secrets)
		}
	})
}
