package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/storage"
	_ "modernc.org/sqlite"
)

type fakeOperator struct {
	mu             sync.Mutex
	provisionCalls int
	deleteCalls    int
	lastDelete     k8s.ObjectRefs
	provisionErr   error
	reconcileErr   error
	managed        []k8s.ObjectRefs
	marked         []k8s.ObjectRefs
}

func (f *fakeOperator) Provision(_ context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	f.mu.Lock()
	f.provisionCalls++
	f.mu.Unlock()
	refs := k8s.ObjectRefs{Namespace: "agents", Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}}
	return refs, f.provisionErr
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
func (f *fakeOperator) Scale(context.Context, k8s.ObjectRefs, int32) error { return nil }
func (f *fakeOperator) Restart(context.Context, k8s.ObjectRefs) error      { return nil }
func (f *fakeOperator) Delete(_ context.Context, ref k8s.ObjectRefs) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	f.lastDelete = ref
	return nil
}
func (f *fakeOperator) Observe(context.Context, k8s.ObjectRefs, func(k8s.Observation)) error {
	return nil
}
func (f *fakeOperator) calls() (int, int, k8s.ObjectRefs) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.provisionCalls, f.deleteCalls, f.lastDelete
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
	s, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func lifecycleConfig() *config.Config {
	return &config.Config{K8sNamespace: "agents", WorkerImageRepository: "ghcr.io/example/codex-worker", WorkerImageDigest: "sha256:" + strings.Repeat("a", 64), WorkerSecretName: "happy-secrets", MaxContainers: 10}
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

func TestSubmitUnavailableRuntimeMarksFailedAndReleaseRebuildsRefs(t *testing.T) {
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
	_, deletes, refs := op.calls()
	if deletes != 1 || refs.Deployment != container.ID || refs.ConfigMap != container.ID+"-config" || len(refs.PVCs) != 3 {
		t.Fatalf("delete calls=%d refs=%+v", deletes, refs)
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

func TestReleasePartialRefsRebuildsMissingNames(t *testing.T) {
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
	_, _, refs := op.calls()
	if refs.Service != "ctr-partial" || refs.ConfigMap != "ctr-partial-config" || len(refs.PVCs) != 3 {
		t.Fatalf("rebuilt refs=%+v", refs)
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

func TestSweepAuditsAffectedContainers(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	store, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-sweep", Name: "sweep-worker", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-running", Name: "running-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, nil, nil, nil, lifecycleConfig(), nil)
	if err := creator.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var action, target, detail string
	if err := db.QueryRow(`SELECT action, target, detail_json FROM audit_logs WHERE action = ?`, "container.create.failed").Scan(&action, &target, &detail); err != nil {
		t.Fatal(err)
	}
	if action != "container.create.failed" || target != "containers" || !strings.Contains(detail, `"stage":"sweep"`) || !strings.Contains(detail, `"affected":1`) {
		t.Fatalf("sweep audit = %s/%s/%s", action, target, detail)
	}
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
	// 注册成功返回前，状态被抢先迁移（模拟 Release 并发）
	if err := store.SetContainerStatus(ctx, "ctr-ab", "released"); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistrar{}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, reg, lifecycleConfig(), nil)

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
	mgr := runtime.NewManager(logger, &errorTokenSource{delErr: errors.New("api down")})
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
		Image:     k8s.ImageSpec{Repository: "ghcr.io/example/codex-worker", Digest: "sha256:" + strings.Repeat("a", 64)},
		Resources: k8s.ResourceSpec{Requests: k8s.ResourceValues{CPU: "500m", Memory: "1Gi"}, Limits: k8s.ResourceValues{CPU: "2", Memory: "4Gi"}},
		Config:    k8s.ConfigProjection{DesiredConfigJSON: `{"revision":7}`},
	}
}

func TestAdoptExistingRegistersRunning(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	op := &fakeOperator{}
	tok := &fakeTokenEnsurer{}
	spec := adoptSpec()

	if err := AdoptExisting(ctx, store, op, &fakeInspector{spec: spec}, tok, "ctr-live", nil); err != nil {
		t.Fatalf("AdoptExisting: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-live")
	if err != nil || got.Status != "running" || got.Name != "live-worker" {
		t.Fatalf("登记结果不符: %+v err=%v", got, err)
	}
	var refs storage.K8sRefs
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if !refs.Complete || refs.Source != "adopted" || refs.Deployment != "ctr-live" || len(refs.SecretRefs) != 1 || refs.SecretRefs[0] != "ctr-live-ipc" {
		t.Fatalf("refs 不符: %+v", refs)
	}
	if got.ConfigJSON != `{"revision":7}` || !strings.Contains(got.ResourcesJSON, `"500m"`) {
		t.Fatalf("期望态反推不符: config=%q resources=%s", got.ConfigJSON, got.ResourcesJSON)
	}
	// 纯登记：不 Provision、Secret 读回一次（不写引用型 Secret）
	if provision, _, _ := op.calls(); provision != 0 {
		t.Fatalf("adopt 不应触发 Provision: %d", provision)
	}
	if tok.calls != 1 {
		t.Fatalf("owned secret 读回应恰一次: %d", tok.calls)
	}
}

func TestAdoptExistingIdempotentGuard(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-live", Name: "live", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	err := AdoptExisting(ctx, store, &fakeOperator{}, &fakeInspector{spec: adoptSpec()}, &fakeTokenEnsurer{}, "ctr-live", nil)
	if err == nil || !strings.Contains(err.Error(), "已登记") {
		t.Fatalf("重复 adopt 应显式失败: %v", err)
	}
}

func TestAdoptExistingValidationFailureNoWrite(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	insp := &fakeInspector{err: errors.New("boom")}
	if err := AdoptExisting(ctx, store, &fakeOperator{}, insp, &fakeTokenEnsurer{}, "ctr-live", nil); err == nil {
		t.Fatal("快照读取失败应上抛")
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); err == nil {
		t.Fatal("校验失败不得写 DB")
	}
}

func TestAdoptExistingSecretReadbackFails(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	tok := &fakeTokenEnsurer{err: errors.New("归属不符")}
	if err := AdoptExisting(ctx, store, &fakeOperator{}, &fakeInspector{spec: adoptSpec()}, tok, "ctr-live", nil); err == nil {
		t.Fatal("owned secret 读回失败应上抛（fail-closed）")
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); err == nil {
		t.Fatal("secret 读回失败不得登记")
	}
}

func TestFormatDialAddr(t *testing.T) {
	if got := formatDialAddr("", "svc", "ns", 4600); got != "svc.ns.svc.cluster.local:4600" {
		t.Fatalf("默认模板不符: %s", got)
	}
	if got := formatDialAddr("{{service}}.{{namespace}}.cluster:{{port}}", "svc", "ns", 4600); got != "svc.ns.cluster:4600" {
		t.Fatalf("占位符模板不符: %s", got)
	}
	if got := formatDialAddr("10.0.0.1:4600", "svc", "ns", 4600); got != "10.0.0.1:4600" {
		t.Fatalf("字面地址应原样: %s", got)
	}
}

func TestManagerRegistrarDialTemplateOverride(t *testing.T) {
	logger := slog.Default()
	mgr := runtime.NewManager(logger, &errorTokenSource{})
	reg := NewManagerRegistrar(mgr, &errorTokenSource{}, "agents", "10.0.0.1:4600", logger)
	// 有界 ctx：字面地址不可达 → 拨号失败 → 退避重试到 ctx 超时
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := reg.Register(ctx, "ctr-x", k8s.ObjectRefs{Namespace: "agents", Service: "anything"}); err == nil {
		t.Fatal("字面模板下注册必然拨号失败（地址不可达），应显式返回错误")
	}
}
