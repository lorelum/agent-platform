package service

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
)

type idleExecutionStore struct {
	Repository
	passes atomic.Int64
}

func (s *idleExecutionStore) ListExecutionWork(context.Context) ([]execution.Execution, error) {
	s.passes.Add(1)
	return nil, nil
}

type orphanScanCounter struct {
	execution.ExecutionOperator
	pods, secrets atomic.Int64
}

func (k *orphanScanCounter) ListExecutionPods(context.Context) (map[string]string, error) {
	k.pods.Add(1)
	return nil, nil
}

func (k *orphanScanCounter) ListExecutionSecrets(context.Context) (map[string]string, error) {
	k.secrets.Add(1)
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
		if passes, pods, secrets := store.passes.Load(), kube.pods.Load(), kube.secrets.Load(); passes != 6 || pods != 1 || secrets != 1 {
			t.Fatalf("after 5s: %d work checks, %d Pod and %d Secret scans", passes, pods, secrets)
		}
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if pods, secrets := kube.pods.Load(), kube.secrets.Load(); pods != 2 || secrets != 2 {
			t.Fatalf("after 30s: %d Pod and %d Secret scans", pods, secrets)
		}
	})
}
