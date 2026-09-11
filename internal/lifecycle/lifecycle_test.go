package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
	_ "modernc.org/sqlite"
)

type fakeOperator struct {
	mu             sync.Mutex
	provisionCalls int
	deleteCalls    int
	lastDelete     k8s.ObjectRefs
	provisionErr   error
}

func (f *fakeOperator) Provision(_ context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	f.mu.Lock()
	f.provisionCalls++
	f.mu.Unlock()
	refs := k8s.ObjectRefs{Namespace: "agents", Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}}
	return refs, f.provisionErr
}
func (f *fakeOperator) Adopt(context.Context, k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	return k8s.ObjectRefs{}, nil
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
	creator := NewCreator(store, op, fakeWaiter{}, NewUnavailableRuntimeRegistrar(), lifecycleConfig(), nil)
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
	creator := NewCreator(store, op, fakeWaiter{}, NewUnavailableRuntimeRegistrar(), lifecycleConfig(), nil)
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
