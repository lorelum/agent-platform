package k8s

import (
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

// BridgeCapacityFixture exposes the test-only bridgeSyncCluster to package k8s_test
// so full-stack HTTP long-poll capacity tests can import httpapi without an import cycle.
type BridgeCapacityFixture struct {
	c *bridgeSyncCluster
}

type CycleRecordSnapshot struct {
	ReconcileOK   map[string]int
	ReconcileErrs map[string]int
	SyncOK        map[string]int
	SyncErrs      map[string]int
}

func NewBridgeCapacityFixture(t *testing.T, workerCount, ompCount int) *BridgeCapacityFixture {
	t.Helper()
	return &BridgeCapacityFixture{c: newBridgeSyncClusterWithOMP(t, workerCount, ompCount, true)}
}

func (f *BridgeCapacityFixture) Store() *storage.Store               { return f.c.store }
func (f *BridgeCapacityFixture) Owner() accounts.User                { return f.c.owner }
func (f *BridgeCapacityFixture) Admission() *usecase.PaseoAdmission  { return f.c.admission }
func (f *BridgeCapacityFixture) Reconciler() *environment.Reconciler { return f.c.reconciler }
func (f *BridgeCapacityFixture) Password(id string) string           { return f.c.passwords[id] }
func (f *BridgeCapacityFixture) ResetStats()                         { f.c.api.resetStats() }
func (f *BridgeCapacityFixture) ResetCycleRecords()                  { f.c.recorder.resetCycle() }

func (f *BridgeCapacityFixture) CycleRecordsSnapshot() CycleRecordSnapshot {
	f.c.recorder.mu.Lock()
	defer f.c.recorder.mu.Unlock()
	cp := func(m map[string]int) map[string]int {
		out := make(map[string]int, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return CycleRecordSnapshot{
		ReconcileOK:   cp(f.c.recorder.reconcileOK),
		ReconcileErrs: cp(f.c.recorder.reconcileErrs),
		SyncOK:        cp(f.c.recorder.syncOK),
		SyncErrs:      cp(f.c.recorder.syncErrs),
	}
}

func (f *BridgeCapacityFixture) HistoryVerifyCount(workerID string) int {
	f.c.recorder.mu.Lock()
	defer f.c.recorder.mu.Unlock()
	return f.c.recorder.historyVerifyCalls[workerID]
}

func (f *BridgeCapacityFixture) ConfigMapStats() (writes, conflicts int) {
	f.c.api.mu.Lock()
	defer f.c.api.mu.Unlock()
	return len(f.c.api.cmWritePayloads), f.c.api.cmConflicts
}

func (f *BridgeCapacityFixture) TargetData(t *testing.T) map[string]string {
	t.Helper()
	return f.c.api.targetData(t)
}

func ExpectedBridgeTargetJSON(id, uid string) string {
	return bridgeTargetJSON(targetForPod(uid, id+".agents.svc.cluster.local"))
}
