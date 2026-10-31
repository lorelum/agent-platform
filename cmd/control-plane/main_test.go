package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/settings"
)

// replicaOperator 是只经 WorkerOperator 窄接口的内存替身（issue #81：cmd 包
// 不得 import k8s.io/*，client-go fake 只在 adapters/kubernetes 使用）。断言对象是
// lifecycle 编排本身——后台对哪些副本期望发起收敛、是否把 running worker
// 缩到 0；真实 REST 语义由 adapters/kubernetes 的 client 测试覆盖。未实现的
// WorkerOperator 操作保持 panic（测试路径不触碰）。
type replicaOperator struct {
	environment.WorkerOperator

	mu        sync.Mutex
	replicas  map[string]int32 // deployment 名 -> 当前副本（伪对象态）
	reads     int              // Reconcile 实际对拍次数（证明多轮真实执行）
	zeroed    int              // 任何路径把副本写成 0 的次数（自动回收哨兵）
	cycleDone chan struct{}    // ListManaged 完成一轮 reconcile 的信号
}

func (o *replicaOperator) Reconcile(_ context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, ok := o.replicas[spec.ContainerID]
	if !ok {
		return environment.ReconcileResult{}, fmt.Errorf("deployment %q not found", spec.ContainerID)
	}
	o.reads++
	want := int32(1)
	if spec.Replicas != nil {
		want = *spec.Replicas
	}
	if want == current {
		return environment.ReconcileResult{}, nil
	}
	o.replicas[spec.ContainerID] = want
	if want == 0 {
		o.zeroed++
	}
	return environment.ReconcileResult{Changed: true}, nil
}

func (o *replicaOperator) Scale(_ context.Context, refs environment.ObjectRefs, to int32) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.replicas[refs.Deployment]; !ok {
		return fmt.Errorf("deployment %q not found", refs.Deployment)
	}
	o.replicas[refs.Deployment] = to
	if to == 0 {
		o.zeroed++
	}
	return nil
}

func (o *replicaOperator) ListManaged(_ context.Context) ([]environment.ObjectRefs, error) {
	o.mu.Lock()
	refs := make([]environment.ObjectRefs, 0, len(o.replicas))
	for name := range o.replicas {
		refs = append(refs, environment.ObjectRefs{Namespace: "agents", ContainerID: name, Deployment: name})
	}
	o.mu.Unlock()
	// cycleDone 在持锁外发送：ReconcileOnce 的 wg.Wait() 已保证本轮所有
	// Reconcile 完成，收到信号即一轮完整对拍（含内存态可见性）。
	o.cycleDone <- struct{}{}
	return refs, nil
}

// state 快照伪对象态与计数（cycleDone 之后调用，goroutine 已同步）。
func (o *replicaOperator) state() (replicas int32, reads, zeroed int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.replicas["worker-id"], o.reads, o.zeroed
}

func TestProductionBackgroundNeverAutomaticallyReleasesEnvironment(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cp.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Migration retirement is tested by the SQLite adapter. This regression
	// exercises only the production background owner against an old running row.
	if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status,created_at,updated_at) VALUES('worker-id','display-name','codex','running','2020-01-01 00:00:00','2020-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO audit_logs(id,who,action,target,detail_json) VALUES('historical','system','container.idle.blocked','container:worker-id','{"field":"turns"}')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Exercise the retired-idle regression on a resident already explicitly switched.
	combination := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v3.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v3.0"}}}
	if err := store.SetK8sRefs(ctx, "worker-id", environment.K8sRefs{Deployment: "worker-id", Service: "worker-id", ConfigMap: "worker-id-config", VolumeClaims: map[string]string{"workspace": "project", "codex-home": "codex-data", "paseo-home": "paseo-data"}, IdentitySecret: "worker-id-paseo-identity", Combination: &combination, Complete: true}); err != nil {
		t.Fatal(err)
	}
	operator := &replicaOperator{replicas: map[string]int32{"worker-id": 1}, cycleDone: make(chan struct{}, 1)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	lifecycle := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents"}, logger)
	configApp := agentconfig.NewApplication(store, nil, lifecycle, nil, nil)
	creator := controlplane.NewCreator(store, lifecycle, configApp, agentconfig.NewCodexService(store), 10)
	_ = creator // Installs the same projection and post-ready coordination as main.
	// Run exactly the production background entry; wait for an observed completed
	// reconcile cycle, never use sleep as a claim about arbitrary idle durations.
	runCycle := func() {
		t.Helper()
		cycleCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); runLifecycleBackground(cycleCtx, lifecycle, logger) }()
		select {
		case <-operator.cycleDone:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("production reconcile did not execute")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("background did not stop")
		}
	}
	for range 3 {
		runCycle()
	}
	c, err := store.GetContainer(ctx, "worker-id")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "running" {
		t.Fatalf("background released running worker: %+v", c)
	}
	replicas, reads, zeroed := operator.state()
	if replicas != 1 {
		t.Fatalf("running replica drift: %d", replicas)
	}
	if zeroed != 0 {
		t.Fatal("automatic background requested Scale 0")
	}
	if reads < 3 {
		t.Fatalf("expected repeated reconcile reads, got %d", reads)
	}
	// Positive control: explicitly released desired state must still repair 1=>0.
	if ok, err := store.ConditionalRelease(ctx, "worker-id"); err != nil || !ok {
		t.Fatalf("manual desired release: %v %v", ok, err)
	}
	runCycle()
	replicas, _, zeroed = operator.state()
	if replicas != 0 {
		t.Fatal("released replica drift was not repaired")
	}
	if zeroed != 1 {
		t.Fatalf("positive control must zero exactly once, got %d", zeroed)
	}
	// Only the historical blocked record may remain; retirement must not append ticks.
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var blocked int
	if err := check.QueryRow(`SELECT count(*) FROM audit_logs WHERE action='container.idle.blocked'`).Scan(&blocked); err != nil {
		t.Fatal(err)
	}
	if blocked != 1 {
		t.Fatalf("idle blocked audit stream continued: %d", blocked)
	}
}
