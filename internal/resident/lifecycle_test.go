package resident

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
	_ "modernc.org/sqlite"
)

type fakeOperator struct {
	resumeCalls        int
	resumeErr          error
	mu                 sync.Mutex
	provisionCalls     int
	deleteCalls        int
	lastDelete         k8s.ObjectRefs
	deleteWithPVCCalls int
	provisionErr       error
	reconcileErr       error
	managed            []k8s.ObjectRefs
	marked             []k8s.ObjectRefs
	scaleCalls         int
	lastScaleTo        int32
	lastScaleRefs      k8s.ObjectRefs
	restartCalls       int
	lastRestartRefs    k8s.ObjectRefs
	// 观测钩子（#117 顺序反例）：装配后置，调用时无锁读——测试先行设置。
	scaleObserver     func(refs k8s.ObjectRefs, to int32)
	provisionObserver func(spec k8s.WorkerSpec)
	lastSpec          *k8s.WorkerSpec
}

func (f *fakeOperator) Provision(ctx context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	if f.provisionObserver != nil {
		f.provisionObserver(spec)
	}
	f.mu.Lock()
	f.provisionCalls++
	f.lastSpec = &spec
	f.mu.Unlock()
	refs := k8s.ObjectRefs{Namespace: "agents", Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}}
	return refs, f.provisionErr
}
func (f *fakeOperator) Resume(ctx context.Context, spec k8s.WorkerSpec, refs k8s.ObjectRefs) (k8s.ObjectRefs, error) {
	f.mu.Lock()
	f.resumeCalls++
	err := f.resumeErr
	f.mu.Unlock()
	if f.provisionObserver != nil {
		f.provisionObserver(spec)
	}
	return refs, err
}

func (f *fakeOperator) Adopt(_ context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	refs := k8s.ObjectRefs{Namespace: "agents", Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}, Secret: spec.ContainerID + "-ipc"}
	return refs, nil
}
func (f *fakeOperator) Reconcile(ctx context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	if f.reconcileErr != nil {
		return k8s.ReconcileResult{}, f.reconcileErr
	}
	refs, err := f.Provision(ctx, spec)
	return k8s.ReconcileResult{Refs: refs, Changed: true}, err
}
func (f *fakeOperator) ListManaged(context.Context) ([]k8s.ObjectRefs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]k8s.ObjectRefs(nil), f.managed...), nil
}
func (f *fakeOperator) MarkOrphan(_ context.Context, ref k8s.ObjectRefs) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, marked := range f.marked {
		if marked.ContainerID == ref.ContainerID {
			return false, nil
		}
	}
	f.marked = append(f.marked, ref)
	return true, nil
}
func (f *fakeOperator) Scale(_ context.Context, refs k8s.ObjectRefs, to int32) error {
	if f.scaleObserver != nil {
		f.scaleObserver(refs, to)
	}
	f.mu.Lock()
	f.scaleCalls++
	f.lastScaleTo = to
	f.lastScaleRefs = refs
	f.mu.Unlock()
	return nil
}
func (f *fakeOperator) Restart(_ context.Context, refs k8s.ObjectRefs) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restartCalls++
	f.lastRestartRefs = refs
	return nil
}

// deleteWithPVCCalls 记录真删除调用（#117 Purge 验收：包含 PVC 的 purge 路径）。
func (f *fakeOperator) DeleteWithPVCs(_ context.Context, ref k8s.ObjectRefs) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	f.lastDelete = ref
	f.deleteWithPVCCalls++
	return nil
}
func (f *fakeOperator) calls() (int, int, k8s.ObjectRefs) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.provisionCalls, f.deleteCalls, f.lastDelete
}

func (f *fakeOperator) scaleStats() (int, int32, k8s.ObjectRefs) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scaleCalls, f.lastScaleTo, f.lastScaleRefs
}

func (f *fakeOperator) deleteWithPVCCallsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleteWithPVCCalls
}

func (f *fakeOperator) lastProvisionSpec() *k8s.WorkerSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastSpec
}

type blockingOperator struct {
	*fakeOperator
	started chan<- string
	release <-chan struct{}
}

func (o *blockingOperator) Provision(ctx context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	refs := k8s.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}}
	select {
	case o.started <- spec.ContainerID:
	case <-ctx.Done():
		return refs, ctx.Err()
	}
	select {
	case <-o.release:
		return refs, nil
	case <-ctx.Done():
		return refs, ctx.Err()
	}
}

type fakeWaiter struct{ err error }

func (f fakeWaiter) WaitReady(context.Context, k8s.ObjectRefs) error { return f.err }

type fakeRegistrar struct {
	mu                             sync.Mutex
	registerCalls, unregisterCalls int
	err                            error
}

func (f *fakeRegistrar) Register(context.Context, string, k8s.ObjectRefs) error {
	f.mu.Lock()
	f.registerCalls++
	f.mu.Unlock()
	return f.err
}
func (f *fakeRegistrar) Unregister(context.Context, string) error {
	f.mu.Lock()
	f.unregisterCalls++
	f.mu.Unlock()
	return f.err
}
func (f *fakeRegistrar) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registerCalls, f.unregisterCalls
}

func openLifecycleStore(t *testing.T) *storage.Store {
	t.Helper()
	s, _ := openLifecycleStorePath(t)
	return s
}

// openLifecycleStorePath 同 openLifecycleStore，并返回库路径（注入非法存储数据用）。
func openLifecycleStorePath(t *testing.T) (*storage.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := storage.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateFrameworkImage(context.Background(), &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"}); err != nil {
		t.Fatalf("seed codex framework image: %v", err)
	}
	return s, path
}

func seedLifecycleImage(t *testing.T, store *storage.Store, framework, repository, tag string) {
	t.Helper()
	if err := store.CreateFrameworkImage(context.Background(), &storage.FrameworkImage{Framework: framework, Repository: repository, Tag: tag}); err != nil {
		t.Fatalf("seed %s framework image: %v", framework, err)
	}
}

func lifecycleConfig() *config.Config {
	return &config.Config{K8sNamespace: "agents", WorkerSecretName: "happy-secrets", MaxContainers: 10}
}

func waitForStatus(t *testing.T, store *storage.Store, id, want string) storage.Container {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err := store.GetContainer(context.Background(), id)
		if err == nil && c.Status == want {
			return c
		}
		time.Sleep(5 * time.Millisecond)
	}
	c, err := store.GetContainer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("container %s status=%s, want %s", id, c.Status, want)
	return c
}

func TestSubmitIdempotentAndRunning(t *testing.T) {
	store := openLifecycleStore(t)
	op := &fakeOperator{}
	reg := &fakeRegistrar{}
	creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
	req := CreateRequest{Name: "worker", Framework: "codex", ConfigJSON: `{}`, IdempotencyKey: "key-1", RequestHash: "hash-1"}
	first, replay, err := creator.Submit(context.Background(), req)
	if err != nil || replay {
		t.Fatalf("first submit=%+v replay=%v err=%v", first, replay, err)
	}
	second, replay, err := creator.Submit(context.Background(), req)
	if err != nil || !replay || second.ID != first.ID {
		t.Fatalf("replay=%+v replay=%v err=%v", second, replay, err)
	}
	waitForStatus(t, store, first.ID, "running")
	stored, err := store.GetContainer(context.Background(), first.ID)
	if err != nil || !strings.Contains(stored.ResourcesJSON, `"250m"`) || !strings.Contains(stored.ResourcesJSON, `"4Gi"`) {
		t.Fatalf("default resources=%q err=%v", stored.ResourcesJSON, err)
	}
	provision, _, _ := op.calls()
	if provision != 1 {
		t.Fatalf("provision calls=%d, want 1", provision)
	}
	registered, _ := reg.counts()
	if registered != 1 {
		t.Fatalf("register calls=%d, want 1", registered)
	}
}

// #117 重定义后：failed 容器可释放（停算力保对象），不再删 k8s 对象——
// 真删除（refs 重建）属 Purge 路径（见 TestPurgePartialRefsRebuildsMissingNames）。
func TestSubmitUnavailableRuntimeMarksFailedAndReleaseScalesToZero(t *testing.T) {
	store := openLifecycleStore(t)
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &releaseOnlyRegistrar{}, lifecycleConfig(), nil)
	container, _, err := creator.Submit(context.Background(), CreateRequest{Name: "worker", Framework: "codex", RequestHash: "hash"})
	if err != nil {
		t.Fatal(err)
	}
	failed := waitForStatus(t, store, container.ID, "failed")
	if failed.K8sRefsJSON == "" {
		t.Fatal("failed provisioning should retain partial refs")
	}
	if err := creator.Release(context.Background(), container.ID); err != nil {
		t.Fatal(err)
	}
	released, err := store.GetContainer(context.Background(), container.ID)
	if err != nil || released.Status != "released" {
		t.Fatalf("released=%+v err=%v", released, err)
	}
	_, deletes, _ := op.calls()
	if deletes != 0 {
		t.Fatalf("release 不删对象（保 PVC/Secret），deleteCalls=%d", deletes)
	}
	calls, to, refs := op.scaleStats()
	if calls != 1 || to != 0 {
		t.Fatalf("scale 期望恰好一次至 0，got calls=%d to=%d", calls, to)
	}
	if refs.Deployment != container.ID || len(refs.PVCs) != 3 {
		t.Fatalf("scale refs=%+v", refs)
	}
}

func TestReleaseRunningUnregisterFailureKeepsStatus(t *testing.T) {
	store := openLifecycleStore(t)
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: "ctr-test", Name: "worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistrar{err: errors.New("unregister failed")}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, reg, lifecycleConfig(), nil)
	if err := creator.Release(context.Background(), "ctr-test"); err == nil {
		t.Fatal("release should fail when unregister fails")
	}
	got, _ := store.GetContainer(context.Background(), "ctr-test")
	if got.Status != "running" {
		t.Fatalf("status=%s, want running", got.Status)
	}
}

// refs 重建语义迁移到 Purge（#117）：partial refs 容器 release 后真删除时
// 补全缺失名字（Service/ConfigMap/PVC×3）。
func TestPurgePartialRefsRebuildsMissingNames(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-partial", Name: "partial-worker", Framework: "codex", Status: "failed", K8sRefsJSON: `{"deployment":"ctr-partial"}`}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &releaseOnlyRegistrar{}, lifecycleConfig(), nil)
	if err := creator.Release(ctx, "ctr-partial"); err != nil {
		t.Fatal(err)
	}
	if err := creator.Purge(ctx, "ctr-partial"); err != nil {
		t.Fatal(err)
	}
	_, _, refs := op.calls()
	if refs.Service != "ctr-partial" || refs.ConfigMap != "ctr-partial-config" || len(refs.PVCs) != 3 {
		t.Fatalf("rebuilt refs=%+v", refs)
	}
	got, err := store.GetContainer(ctx, "ctr-partial")
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		t.Fatal(err)
	}
	if err == nil {
		t.Fatalf("purge 后应真删行（ADR 0013），残留行=%+v", got)
	}
}

// ADR 0013 回归：purge 真删容器行，容器
// 名释放可复用（修复前：终态墓碑行保留，containers.name UNIQUE 被永久占用）。
func TestPurgeDeletesRowAndFreesName(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-delrow", Name: "delrow-worker", Framework: "codex", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &releaseOnlyRegistrar{}, lifecycleConfig(), nil)
	if err := creator.Release(ctx, "ctr-delrow"); err != nil {
		t.Fatal(err)
	}
	if err := creator.Purge(ctx, "ctr-delrow"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetContainer(ctx, "ctr-delrow"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("purge 后容器行应删除，got err=%v", err)
	}
	// 名字释放：同名新建不再撞 containers.name UNIQUE
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-delrow-2", Name: "delrow-worker", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatalf("purge 后同名复用应成功: %v", err)
	}
}

// deleting 残留行重入幂等（ADR 0013）：补完 DB 收尾，且不再触发集群删除——
// deleting 仅在 DeleteWithPVCs 成功后写入，对象已删净。
func TestPurgeReentryOnDeletingRowFinishesWithoutClusterCall(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-stuck", Name: "stuck-worker", Framework: "codex", Status: "deleting"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &releaseOnlyRegistrar{}, lifecycleConfig(), nil)
	if err := creator.Purge(ctx, "ctr-stuck"); err != nil {
		t.Fatal(err)
	}
	if op.deleteWithPVCCalls != 0 {
		t.Fatalf("deleting 重入不应再删集群对象，calls=%d", op.deleteWithPVCCalls)
	}
	if _, err := store.GetContainer(ctx, "ctr-stuck"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("重入后行应删除，got err=%v", err)
	}
}

func TestReleaseAlreadyReleasedWithoutOperatorIsIdempotent(t *testing.T) {
	store := openLifecycleStore(t)
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: "ctr-released", Name: "released-worker", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, nil, nil, nil, lifecycleConfig(), nil)
	if err := creator.Release(context.Background(), "ctr-released"); err != nil {
		t.Fatalf("released idempotency: %v", err)
	}
}

// —— #117 生命周期测试 ——

// 顺序反例（计划硬约束）：Release 的 ConditionalRelease CAS 必须先于 Scale 0——
// 否则 CAS 前的 60s reconcile 窗口会按旧期望（replicas=1）把 0 副本修回（drift）。
// 黑盒观测：Scale(0) 被调用的那一刻读 DB 状态，必须已是 released。
func TestReleaseCASPrecedesScaleZero(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-order", Name: "order-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	statusAtScale := ""
	op.scaleObserver = func(_ k8s.ObjectRefs, to int32) {
		if to != 0 {
			return
		}
		if c, err := store.GetContainer(ctx, "ctr-order"); err == nil {
			statusAtScale = c.Status
		}
	}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := creator.Release(ctx, "ctr-order"); err != nil {
		t.Fatal(err)
	}
	if statusAtScale != "released" {
		t.Fatalf("Scale(0) 时 DB 状态=%q，CAS 必须先于 Scale（drift 防序）", statusAtScale)
	}
}

// 顺序反例（方向相反）：Wake 的 ConditionalWake CAS 必须先于重供给——
// Provision 被调用的那一刻 DB 必须已 running，reconcile 才能按 running⇒1 兜底。
// 白名单拒非法迁移（transitionAllowed 纯函数表驱动）；自环 = 幂等重写放行
//（wake 路径 CAS 先置 running，重供给完成后再写一次 running）。
func TestTransitionWhitelist(t *testing.T) {
	legal := [][2]string{
		{"creating", "running"}, {"creating", "failed"},
		{"running", "released"}, {"running", "failed"},
		{"failed", "creating"}, {"failed", "released"},
		{"released", "creating"}, {"released", "deleting"},
		{"running", "running"}, {"creating", "creating"},
	}
	for _, tr := range legal {
		if !transitionAllowed(tr[0], tr[1]) {
			t.Errorf("合法迁移被拒：%s → %s", tr[0], tr[1])
		}
	}
	illegal := [][2]string{
		{"creating", "released"}, {"creating", "deleting"},
		{"running", "creating"}, {"running", "deleting"},
		{"failed", "running"}, {"failed", "deleting"},
		{"released", "running"}, {"released", "failed"},
		{"deleting", "running"}, {"deleting", "released"},
		{"unknown-future", "running"},
	}
	for _, tr := range illegal {
		if transitionAllowed(tr[0], tr[1]) {
			t.Errorf("非法迁移被放行：%s → %s", tr[0], tr[1])
		}
	}
}

// TestSetStatusGuardedRejectsIllegal 守卫直写点（ADR 0006 决策 1）：
// 非法迁移 typed error 且不入库；自环幂等放行。
func TestSetStatusGuardedRejectsIllegal(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-guard", Name: "guard-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	if err := creator.setStatusGuarded(ctx, "ctr-guard", "running", "deleting"); err == nil || !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("running→deleting 应被白名单拒绝，got %v", err)
	}
	got, _ := store.GetContainer(ctx, "ctr-guard")
	if got.Status != "running" {
		t.Fatalf("非法迁移不得入库，status=%s", got.Status)
	}
	// 自环（幂等重写）放行
	if err := creator.setStatusGuarded(ctx, "ctr-guard", "running", "running"); err != nil {
		t.Fatalf("running→running 幂等重写应放行：%v", err)
	}
	// 合法迁移放行
	if err := creator.setStatusGuarded(ctx, "ctr-guard", "running", "released"); err != nil {
		t.Fatalf("running→released 合法迁移应放行：%v", err)
	}
}

// Purge 前置与幂等：非 released 拒冲突；deleting 重入幂等成功。
func TestPurgeGuardsAndIdempotency(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-pg", Name: "pg-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := creator.Purge(ctx, "ctr-pg"); err == nil || !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("running 容器 Purge 应 ErrConflict，got %v", err)
	}
	if _, deletes, _ := op.calls(); deletes != 0 {
		t.Fatalf("拒绝路径不得删对象，deleteCalls=%d", deletes)
	}
	if err := creator.Release(ctx, "ctr-pg"); err != nil {
		t.Fatal(err)
	}
	if err := creator.Purge(ctx, "ctr-pg"); err != nil {
		t.Fatal(err)
	}
	if op.deleteWithPVCCallsCount() != 1 {
		t.Fatalf("DeleteWithPVCs 恰一次，got %d", op.deleteWithPVCCallsCount())
	}
	// 完成后重入：行已删除（ADR 0013）→ ErrNotFound（HTTP 404）；
	// deleting 残留行的补完收尾另见 TestPurgeReentryOnDeletingRowFinishesWithoutClusterCall
	if err := creator.Purge(ctx, "ctr-pg"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("完成后重入应 ErrNotFound，got %v", err)
	}
	if op.deleteWithPVCCallsCount() != 1 {
		t.Fatalf("重入不得重复删除，got %d", op.deleteWithPVCCallsCount())
	}
}

func TestContainerOperationsAreIndependent(t *testing.T) {
	store := openLifecycleStore(t)
	started := make(chan string, 2)
	release := make(chan struct{})
	op := &blockingOperator{fakeOperator: &fakeOperator{}, started: started, release: release}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	first, _, err := creator.Submit(context.Background(), CreateRequest{Name: "worker-a", Framework: "codex", ConfigJSON: `{}`, RequestHash: "hash-a"})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := creator.Submit(context.Background(), CreateRequest{Name: "worker-b", Framework: "codex", ConfigJSON: `{}`, RequestHash: "hash-b"})
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	deadline := time.After(500 * time.Millisecond)
	for len(seen) < 2 {
		select {
		case id := <-started:
			seen[id] = true
		case <-deadline:
			close(release)
			t.Fatalf("different containers should provision concurrently, started=%v", seen)
		}
	}
	close(release)
	waitForStatus(t, store, first.ID, "running")
	waitForStatus(t, store, second.ID, "running")
}

func TestReleaseDifferentContainerIsNotBlockedByProvision(t *testing.T) {
	store := openLifecycleStore(t)
	started := make(chan string, 1)
	release := make(chan struct{})
	op := &blockingOperator{fakeOperator: &fakeOperator{}, started: started, release: release}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	creating, _, err := creator.Submit(context.Background(), CreateRequest{Name: "creating-worker", Framework: "codex", ConfigJSON: `{}`, RequestHash: "hash-creating"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("provision did not start")
	}
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: "ctr-release", Name: "release-worker", Framework: "codex", Status: "failed"}); err != nil {
		t.Fatal(err)
	}

	released := make(chan error, 1)
	go func() { released <- creator.Release(context.Background(), "ctr-release") }()
	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("release: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(release)
		t.Fatalf("release of another container was blocked by provisioning %s", creating.ID)
	}
	close(release)
	waitForStatus(t, store, creating.ID, "running")
}

func TestReconcileContinuesCreatingResidue(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-resume", Name: "resume-worker", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(ctx, "ctr-resume")
	if err != nil || got.Status != "running" {
		t.Fatalf("resumed container=%+v err=%v", got, err)
	}
}

func TestReconcileRunningSpecDriftMarksFailed(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-drift", Name: "drift-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{reconcileErr: k8s.ErrSpecDrift}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(ctx, "ctr-drift")
	if err != nil || got.Status != "failed" || got.FailureReason != storage.FailureReasonSpecDrift {
		t.Fatalf("drift container=%+v err=%v", got, err)
	}
}

func TestReconcileMarksOrphanWithoutDeleting(t *testing.T) {
	store := openLifecycleStore(t)
	op := &fakeOperator{managed: []k8s.ObjectRefs{{ContainerID: "ctr-orphan", Deployment: "ctr-orphan", ConfigMap: "ctr-orphan-config"}}}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	reconciler := NewReconciler(creator, nil)
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(op.marked) != 1 || op.marked[0].ContainerID != "ctr-orphan" {
		t.Fatalf("marked=%+v", op.marked)
	}
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(op.marked) != 1 {
		t.Fatalf("orphan should be marked idempotently, marked=%+v", op.marked)
	}
}

func TestRetryableFailureReasons(t *testing.T) {
	for _, reason := range []string{storage.FailureReasonImagePullBackoff, storage.FailureReasonQuotaExceeded, storage.FailureReasonPVCConflict, storage.FailureReasonProvisionFailed} {
		if !retryableFailureReason(reason) {
			t.Errorf("%s should be retryable", reason)
		}
	}
	if !retryableFailureReason(storage.FailureReasonRuntimeUnavailable) {
		t.Error("runtime_unavailable should be retryable (light path, #88)")
	}
	// #117 唤醒自愈：WaitReady 超时必须可重试——否则唤醒链的「失败由
	// 重试循环收敛」承诺对 ready_timeout 落空（live #119 后续发现）。
	if !retryableFailureReason(storage.FailureReasonReadyTimeout) {
		t.Error("ready_timeout should be retryable (wake self-heal, #117)")
	}
	if retryEligible(time.Now().UTC().Format("2006-01-02 15:04:05"), time.Now().UTC()) {
		t.Error("fresh failure should not be immediately retryable")
	}
}

func TestReconcileRetriesOldFailedContainer(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	store, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedLifecycleImage(t, store, "codex", "ghcr.io/example/codex-worker", "baseline-v2.15")
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-retry", Name: "retry-worker", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonProvisionFailed}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE containers SET updated_at = datetime('now', '-2 minutes') WHERE id = 'ctr-retry'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	_ = db.Close()
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(ctx, "ctr-retry")
	if err != nil || got.Status != "running" || got.FailureReason != "" {
		t.Fatalf("retried container=%+v err=%v", got, err)
	}
	provision, _, _ := op.calls()
	if provision != 1 {
		t.Fatalf("provision calls=%d, want 1", provision)
	}
}

func TestFailureAuditDeduplicatesSameReason(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	store, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedLifecycleImage(t, store, "codex", "ghcr.io/example/codex-worker", "baseline-v2.15")
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: "ctr-audit", Name: "audit-worker", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, nil, nil, nil, lifecycleConfig(), nil)
	creator.fail("ctr-audit", "ready", context.DeadlineExceeded)
	creator.fail("ctr-audit", "ready", context.DeadlineExceeded)
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = 'container.create.failed' AND target = 'container:ctr-audit'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("failure audit count=%d, want 1", count)
	}
}

// releaseOnlyRegistrar 注册恒失败（模拟 runtime_unavailable 形成失败态）、
// 注销可用（#88 起 Release 对任何状态先幂等 Unregister——真实 registrar 满足此契约）。
type releaseOnlyRegistrar struct{}

func (releaseOnlyRegistrar) Register(context.Context, string, k8s.ObjectRefs) error {
	return ErrRuntimeUnavailable
}
func (releaseOnlyRegistrar) Unregister(context.Context, string) error { return nil }

// —— #88 注册恢复轻路径 ——

// completeRefs 构造完整 refs（refsComplete 判据：Complete=true）。
func completeRefs() storage.K8sRefs {
	return storage.K8sRefs{
		Deployment: "ctr-x", Service: "ctr-x", ConfigMap: "ctr-x-config",
		PVCs:       []string{"ctr-x-workspace", "ctr-x-codex", "ctr-x-paseo"},
		SecretRefs: []string{"ctr-x-ipc"}, Complete: true, Source: "provisioned",
	}
}

// ageStoreContainer 把 updated_at 拨回重试资格窗口之外（retryEligible）。
func ageStoreContainer(t *testing.T, dbPath, id string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE containers SET updated_at = datetime('now', '-2 minutes') WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// TestRetryRegisterLightPathRecovers failed(runtime_unavailable) + refs 完整 →
// 只重注册（不 Provision/WaitReady），CAS 迁移 running。
func TestRetryRegisterLightPathRecovers(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-lp", Name: "lp", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonRuntimeUnavailable}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetK8sRefs(ctx, "ctr-lp", completeRefs()); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	reg := &fakeRegistrar{}
	creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)

	container, err := store.GetContainer(ctx, "ctr-lp")
	if err != nil {
		t.Fatal(err)
	}
	creator.RetryRegister(ctx, container)

	got, err := store.GetContainer(ctx, "ctr-lp")
	if err != nil || got.Status != "running" || got.FailureReason != "" {
		t.Fatalf("轻路径恢复后 container=%+v err=%v", got, err)
	}
	provision, _, _ := op.calls()
	registerCalls, unregisterCalls := reg.counts()
	if provision != 0 || registerCalls != 1 || unregisterCalls != 0 {
		t.Fatalf("轻路径调用形态错误: provision=%d register=%d unregister=%d", provision, registerCalls, unregisterCalls)
	}
}

// TestRetryRegisterAbandonsWhenSuperseded released 抢先（CAS 0 行）→ 不迁移
// 状态 + 注销通道（迟到注册不得覆盖人工动作）。
func TestRetryRegisterAbandonsWhenSuperseded(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-ab", Name: "ab", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonRuntimeUnavailable}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetK8sRefs(ctx, "ctr-ab", completeRefs()); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistrar{}
	op := &fakeOperator{provisionObserver: func(k8s.WorkerSpec) {
		if err := store.SetContainerStatus(ctx, "ctr-ab", "released"); err != nil {
			t.Fatal(err)
		}
	}}
	creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)

	container, err := store.GetContainer(ctx, "ctr-ab")
	if err != nil {
		t.Fatal(err)
	}
	creator.RetryRegister(ctx, container)

	got, err := store.GetContainer(ctx, "ctr-ab")
	if err != nil || got.Status != "released" {
		t.Fatalf("released 被迟到注册覆盖: %+v err=%v", got, err)
	}
	registerCalls, unregisterCalls := reg.counts()
	if registerCalls != 1 || unregisterCalls != 1 {
		t.Fatalf("abandoned 应注销通道: register=%d unregister=%d", registerCalls, unregisterCalls)
	}
}

// TestReconcileLightPathDispatch reconciler 分派：runtime_unavailable + refs
// 完整 → 轻路径（不 Provision）；refs 不完整 → 回落重路径（Provision 补齐）。
func TestReconcileLightPathDispatch(t *testing.T) {
	ctx := context.Background()
	// seed 建 store + failed(runtime_unavailable) 容器（拨老 updated_at），返回
	// store 与 dbPath。
	seed := func(t *testing.T, id string, refs *storage.K8sRefs) (*storage.Store, string) {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "store.db")
		store, err := storage.Open(ctx, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		seedLifecycleImage(t, store, "codex", "ghcr.io/example/codex-worker", "baseline-v2.15")
		if err := store.CreateContainer(ctx, &storage.Container{ID: id, Name: id, Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonRuntimeUnavailable}); err != nil {
			t.Fatal(err)
		}
		if refs != nil {
			if err := store.SetK8sRefs(ctx, id, *refs); err != nil {
				t.Fatal(err)
			}
		}
		ageStoreContainer(t, dbPath, id)
		return store, dbPath
	}

	t.Run("complete refs 走轻路径", func(t *testing.T) {
		refs := completeRefs()
		store, _ := seed(t, "ctr-full", &refs)
		op := &fakeOperator{}
		reg := &fakeRegistrar{}
		creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
		if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		provision, _, _ := op.calls()
		registerCalls, _ := reg.counts()
		if provision != 0 || registerCalls != 1 {
			t.Fatalf("轻路径分派错误: provision=%d register=%d", provision, registerCalls)
		}
		got, _ := store.GetContainer(ctx, "ctr-full")
		if got.Status != "running" {
			t.Fatalf("轻路径未恢复 running: %+v", got)
		}
	})
	t.Run("partial refs 回落重路径", func(t *testing.T) {
		partial := completeRefs()
		partial.Complete = false
		store, _ := seed(t, "ctr-partial", &partial)
		op := &fakeOperator{}
		reg := &fakeRegistrar{}
		creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
		if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
		provision, _, _ := op.calls()
		if provision != 1 {
			t.Fatalf("partial refs 应回落重路径（Provision 补齐）: provision=%d", provision)
		}
		got, _ := store.GetContainer(ctx, "ctr-partial")
		if got.Status != "running" {
			t.Fatalf("重路径未恢复 running: %+v", got)
		}
	})
}

// errorTokenSource 可注入 Delete 失败的 TokenSource（F1 测试）。
type errorTokenSource struct{ delErr error }

func (e *errorTokenSource) GetOrCreate(context.Context, string) (string, error) { return "tok", nil }
func (e *errorTokenSource) Get(context.Context, string) (string, error)         { return "tok", nil }
func (e *errorTokenSource) Delete(context.Context, string) error                { return e.delErr }
func (e *errorTokenSource) Watch(string, func()) func()                         { return func() {} }

// TestManagerRegistrarSecretCleanupFailure owned Secret 清理失败显式上抛
// （不吞——吞错会让 Secret 永久遗留且无重试路径，review #90 F1）。
func TestManagerRegistrarSecretCleanupFailure(t *testing.T) {
	logger := slog.Default()
	mgr := workerops.NewManager(logger, &errorTokenSource{delErr: errors.New("api down")})
	reg := NewManagerRegistrar(mgr, &errorTokenSource{delErr: errors.New("api down")}, "agents", "", logger)
	if err := reg.Unregister(context.Background(), "ctr-x"); err == nil {
		t.Fatal("Secret 清理失败应显式上抛（不吞）")
	}
	okReg := NewManagerRegistrar(mgr, &errorTokenSource{}, "agents", "", logger)
	if err := okReg.Unregister(context.Background(), "ctr-x"); err != nil {
		t.Fatalf("清理成功路径不应报错: %v", err)
	}
}

// TestReleaseRetriesOwnedSecretCleanup 清理失败 → Release 失败且不标记
// released；清理恢复后重复 DELETE 收敛（可重试路径）。
func TestReleaseRetriesOwnedSecretCleanup(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-sec", Name: "sec", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonRuntimeUnavailable}); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistrar{err: errors.New("清理 owned ipc secret: api down")}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, reg, lifecycleConfig(), nil)

	if err := creator.Release(ctx, "ctr-sec"); err == nil {
		t.Fatal("Secret 清理失败时 Release 不应报告成功")
	}
	got, err := store.GetContainer(ctx, "ctr-sec")
	if err != nil || got.Status == "released" {
		t.Fatalf("清理失败时不应标记 released: %+v err=%v", got, err)
	}

	reg.mu.Lock()
	reg.err = nil
	reg.mu.Unlock()
	if err := creator.Release(ctx, "ctr-sec"); err != nil {
		t.Fatalf("清理恢复后重试 Release: %v", err)
	}
	got, err = store.GetContainer(ctx, "ctr-sec")
	if err != nil || got.Status != "released" {
		t.Fatalf("重试后应 released: %+v err=%v", got, err)
	}
	if _, unregisterCalls := reg.counts(); unregisterCalls != 2 {
		t.Fatalf("unregister 调用 = %d，应为 2（重试清理）", unregisterCalls)
	}
}

// —— #91：纳管登记与拨号模板 ——

type fakeInspector struct {
	spec k8s.WorkerSpec
	err  error
}

func (f *fakeInspector) InspectWorker(context.Context, string) (k8s.WorkerSpec, error) {
	return f.spec, f.err
}

type fakeTokenEnsurer struct {
	calls int
	err   error
}

func (f *fakeTokenEnsurer) GetOrCreateIPCToken(context.Context, string) (string, error) {
	f.calls++
	return "tok", f.err
}

func adoptSpec() k8s.WorkerSpec {
	return k8s.WorkerSpec{
		ContainerID: "ctr-live", Name: "live-worker", Framework: "codex", Namespace: "agents",
		Image:     k8s.ImageSpec{Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"},
		Resources: k8s.ResourceSpec{Requests: k8s.ResourceValues{CPU: "500m", Memory: "1Gi"}, Limits: k8s.ResourceValues{CPU: "2", Memory: "4Gi"}},
		Config:    k8s.ConfigProjection{DesiredConfigJSON: `{"revision":7}`},
	}
}

// TestReconcilerVisitsReleasedWithZeroReplicas released 容器参与 reconcile
// （#117）：workerSpec 推导 replicas=0 参与对拍（Scale 0 断链自愈）；对象缺失
// 只跳过，不打 failed（released→failed 不在白名单）。
func TestReconcilerVisitsReleasedWithZeroReplicas(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-rel", Name: "rel-worker", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	r := NewReconciler(creator, nil)
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := op.lastProvisionSpec()
	if spec == nil || spec.ContainerID != "ctr-rel" || spec.Replicas == nil || *spec.Replicas != 0 {
		t.Fatalf("released 期望以 replicas=0 参与对拍，got %+v", spec)
	}

	// 对象缺失（ErrObjectNotFound）：跳过且保持 released
	op2 := &fakeOperator{reconcileErr: k8s.ErrObjectNotFound}
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-rel2", Name: "rel2-worker", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	creator2 := NewCreator(store, op2, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := NewReconciler(creator2, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(ctx, "ctr-rel2")
	if err != nil || got.Status != "released" {
		t.Fatalf("对象缺失的 released 容器应保持 released（不打 failed），got=%+v err=%v", got, err)
	}
}

func (f *fakeOperator) ReconcileConfig(ctx context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	return f.Reconcile(ctx, spec)
}

const (
	validResourcesJSON   = `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"1","memory":"1Gi"}}`
	invalidResourcesJSON = `{"requests":{"cpu":"1"},"foo":"bar"}`
)

// injectStoredResources 绕过 CreateContainer 入口校验，直接写入非法 resources_json（临时测试库）。
func injectStoredResources(t *testing.T, dbPath, id, raw string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE containers SET resources_json = ? WHERE id = ?`, raw, id); err != nil {
		t.Fatal(err)
	}
}

// requireSpecFailure 断言非法期望态经既有 fail 通道落为 failed/provision_failed。
func requireSpecFailure(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	got, err := store.GetContainer(context.Background(), id)
	if err != nil || got.Status != "failed" || got.FailureReason != storage.FailureReasonProvisionFailed {
		t.Fatalf("container %s=%+v err=%v, want failed/provision_failed", id, got, err)
	}
}

// 非空非法 resources_json 必须返回保留原因的错误且不产出 spec；空值保持缺省零资源。
func TestWorkerSpecResourcesFailClosed(t *testing.T) {
	ctx := context.Background()
	creator := NewCreator(openLifecycleStore(t), &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	render := func(raw string) (k8s.WorkerSpec, error) {
		return creator.workerSpec(ctx, storage.Container{ID: "ctr-res", Name: "res", Framework: "codex", Status: "running", ConfigJSON: `{}`, ResourcesJSON: raw})
	}
	if _, err := render(`{"requests":`); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("syntax error cause not preserved: %v", err)
	}
	for _, raw := range []string{`{"requests":`, invalidResourcesJSON} {
		if spec, err := render(raw); err == nil || spec.ContainerID != "" {
			t.Fatalf("invalid %s produced spec=%+v err=%v", raw, spec, err)
		}
	}
	if spec, err := render(""); err != nil || spec.Resources != (k8s.ResourceSpec{}) {
		t.Fatalf("empty default: resources=%+v err=%v", spec.Resources, err)
	}
	spec, err := render(validResourcesJSON)
	want := k8s.ResourceSpec{Requests: k8s.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: k8s.ResourceValues{CPU: "1", Memory: "1Gi"}}
	if err != nil || spec.Resources != want {
		t.Fatalf("valid resources: %+v err=%v", spec.Resources, err)
	}
}

// 创建中：fresh 走 Provision，retained 走 Resume；非法期望态在 workerSpec 即失败，
// operator 与 runtime 注册均不被调用。
func TestProvisionInvalidStoredResourcesStopsBeforeOperator(t *testing.T) {
	cases := []struct {
		name     string
		retained bool
		retry    bool
	}{{"fresh", false, false}, {"retained", true, false}, {"failed-retry", false, true}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, dbPath := openLifecycleStorePath(t)
			seed := &storage.Container{ID: "ctr-bad", Name: "bad", Framework: "codex", Status: "creating", ResourcesJSON: validResourcesJSON}
			if tc.retry {
				seed.Status = "failed"
				seed.FailureReason = storage.FailureReasonProvisionFailed
			}
			if err := store.CreateContainer(ctx, seed); err != nil {
				t.Fatal(err)
			}
			if tc.retained {
				if err := store.SetK8sRefs(ctx, "ctr-bad", completeRefs()); err != nil {
					t.Fatal(err)
				}
			}
			injectStoredResources(t, dbPath, "ctr-bad", invalidResourcesJSON)
			container, err := store.GetContainer(ctx, "ctr-bad")
			if err != nil {
				t.Fatal(err)
			}
			op := &fakeOperator{}
			reg := &fakeRegistrar{}
			creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
			if tc.retry {
				container.UpdatedAt = time.Now().UTC().Add(-2 * retryMinimumAge).Format("2006-01-02 15:04:05")
				NewReconciler(creator, nil).retryFailed(ctx, container)
			} else {
				creator.provisionLockedWithContext(ctx, container)
			}
			requireSpecFailure(t, store, "ctr-bad")
			if provision, _, _ := op.calls(); provision != 0 || op.resumeCalls != 0 {
				t.Fatalf("operator entered: provision=%d resume=%d", provision, op.resumeCalls)
			}
			if registered, _ := reg.counts(); registered != 0 {
				t.Fatalf("runtime registered %d times", registered)
			}
		})
	}
}

// failed(runtime_unavailable) 轻路径：非法期望态不 Resume、不注册，错误经既有 fail 通道记录。
func TestRetryRegisterInvalidStoredResourcesDoesNotRegister(t *testing.T) {
	ctx := context.Background()
	store, dbPath := openLifecycleStorePath(t)
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-lpbad", Name: "lpbad", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonRuntimeUnavailable, ResourcesJSON: validResourcesJSON}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetK8sRefs(ctx, "ctr-lpbad", completeRefs()); err != nil {
		t.Fatal(err)
	}
	injectStoredResources(t, dbPath, "ctr-lpbad", invalidResourcesJSON)
	container, err := store.GetContainer(ctx, "ctr-lpbad")
	if err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	reg := &fakeRegistrar{}
	creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
	creator.RetryRegister(ctx, container)
	requireSpecFailure(t, store, "ctr-lpbad")
	if op.resumeCalls != 0 {
		t.Fatalf("retained resume entered: %d", op.resumeCalls)
	}
	if registered, _ := reg.counts(); registered != 0 {
		t.Fatalf("runtime registered %d times", registered)
	}
}

// running/released 对拍：非法期望态不调用 operator.Reconcile（Deployment 更新）与 Scale，
// 状态与 failure 不变（配置级错误只记录，现有 Pod 保留）。
func TestReconcileInvalidStoredResourcesLeavesPodUntouched(t *testing.T) {
	for _, status := range []string{"running", "released"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			store, dbPath := openLifecycleStorePath(t)
			id := "ctr-" + status
			if err := store.CreateContainer(ctx, &storage.Container{ID: id, Name: status, Framework: "codex", Status: status, ResourcesJSON: validResourcesJSON}); err != nil {
				t.Fatal(err)
			}
			if err := store.SetK8sRefs(ctx, id, completeRefs()); err != nil {
				t.Fatal(err)
			}
			injectStoredResources(t, dbPath, id, invalidResourcesJSON)
			op := &fakeOperator{}
			creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
			if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetContainer(ctx, id)
			if err != nil || got.Status != status || got.FailureReason != "" {
				t.Fatalf("status changed: %+v err=%v", got, err)
			}
			if provision, _, _ := op.calls(); provision != 0 {
				t.Fatalf("Deployment reconcile entered: provision=%d", provision)
			}
			if scaleCalls, _, _ := op.scaleStats(); scaleCalls != 0 {
				t.Fatalf("scale entered: %d", scaleCalls)
			}
		})
	}
}

// wake 准入只转 creating（既定状态变化）；随后 reconcile 供给链在 workerSpec 失败，不 Resume、不 Provision。
func TestWakeInvalidStoredResourcesFailsInReconcile(t *testing.T) {
	ctx := context.Background()
	store, dbPath := openLifecycleStorePath(t)
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-wake", Name: "wake", Framework: "codex", Status: "released", ResourcesJSON: validResourcesJSON}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetK8sRefs(ctx, "ctr-wake", completeRefs()); err != nil {
		t.Fatal(err)
	}
	injectStoredResources(t, dbPath, "ctr-wake", invalidResourcesJSON)
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	woken, err := creator.RequestWake(ctx, "ctr-wake")
	if err != nil || woken.Status != "creating" {
		t.Fatalf("wake admission: %+v err=%v", woken, err)
	}
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	requireSpecFailure(t, store, "ctr-wake")
	if provision, _, _ := op.calls(); provision != 0 || op.resumeCalls != 0 {
		t.Fatalf("operator entered: provision=%d resume=%d", provision, op.resumeCalls)
	}
}

// 激活链在 ReconcileConfig 之前由 workerSpec 失败：非法存储资源不 patch ConfigMap。
func TestCatalogActivationInvalidStoredResourcesSkipsConfigMap(t *testing.T) {
	ctx := context.Background()
	store, dbPath := openLifecycleStorePath(t)
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-cat", Name: "cat", Framework: "codex", Status: "running", ResourcesJSON: validResourcesJSON}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetK8sRefs(ctx, "ctr-cat", completeRefs()); err != nil {
		t.Fatal(err)
	}
	injectStoredResources(t, dbPath, "ctr-cat", invalidResourcesJSON)
	seedProfile(t, store, "prof-a")
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := creator.activateCatalogProfileChain("ctr-cat", "prof-a"); err == nil {
		t.Fatal("activation with invalid stored resources must fail")
	}
	if provision, _, _ := op.calls(); provision != 0 {
		t.Fatalf("ConfigMap reconcile entered: provision=%d", provision)
	}
}
