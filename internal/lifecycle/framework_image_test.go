package lifecycle

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
	_ "modernc.org/sqlite"
)

// imageStateOperator models the worker's desired image/replica state; it never
// imports client-go (the real API semantics are tested in internal/k8s).
type imageStateOperator struct {
	*fakeOperator
	mu      sync.Mutex
	workers map[string]k8s.WorkerSpec
	writes  int
}

func newImageStateOperator() *imageStateOperator {
	return &imageStateOperator{fakeOperator: &fakeOperator{}, workers: make(map[string]k8s.WorkerSpec)}
}
func (o *imageStateOperator) Provision(_ context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.workers[spec.ContainerID] = spec
	o.writes++
	return k8s.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID}, nil
}
func (o *imageStateOperator) Reconcile(_ context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	old, ok := o.workers[spec.ContainerID]
	if !ok {
		return k8s.ReconcileResult{}, k8s.ErrObjectNotFound
	}
	changed := old.Image != spec.Image || replicaValue(old.Replicas) != replicaValue(spec.Replicas)
	if changed {
		o.workers[spec.ContainerID] = spec
		o.writes++
	}
	return k8s.ReconcileResult{Changed: changed}, nil
}
func replicaValue(p *int32) int32 {
	if p == nil {
		return 1
	}
	return *p
}
func (o *imageStateOperator) snapshot(id string) (k8s.WorkerSpec, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.workers[id], o.writes
}

func TestMappingUpdateFlowsToRunningAndReleasedWorkerSpecs(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	op := newImageStateOperator()
	for _, state := range []string{"running", "released"} {
		id := "ctr-" + state
		if err := store.CreateContainer(ctx, &storage.Container{ID: id, Name: id, Framework: "codex", Status: state}); err != nil {
			t.Fatal(err)
		}
		container, err := store.GetContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil).workerSpec(ctx, container)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := op.Provision(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpdateFrameworkImage(ctx, "codex", &storage.FrameworkImage{Repository: "registry.internal:5000/worker", Tag: "baseline-v2.16"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"running", "released"} {
		spec, _ := op.snapshot("ctr-" + state)
		if spec.Image.Repository != "registry.internal:5000/worker" || spec.Image.Tag != "baseline-v2.16" || replicaValue(spec.Replicas) != map[string]int32{"running": 1, "released": 0}[state] {
			t.Errorf("%s did not converge to mapping: %+v", state, spec)
		}
	}
}

func TestMissingMappingStopsAdmissionAndOperatorWrites(t *testing.T) {
	ctx := context.Background()
	store := openUnmappedLifecycleStore(t)
	op := newImageStateOperator()
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	_, _, err := creator.Submit(ctx, CreateRequest{Name: "missing", Framework: "codex", IdempotencyKey: "missing", RequestHash: "hash"})
	if !errors.Is(err, storage.ErrFrameworkImageUnavailable) || !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Submit missing mapping: %v", err)
	}
	if _, err := creator.workerSpec(ctx, storage.Container{ID: "ctr-missing", Framework: "codex"}); !errors.Is(err, storage.ErrFrameworkImageUnavailable) {
		t.Fatalf("workerSpec missing mapping: %v", err)
	}
	if _, writes := op.snapshot("ctr-missing"); writes != 0 {
		t.Fatalf("missing mapping wrote operator: %d", writes)
	}
	containers, err := store.ListContainers(ctx)
	if err != nil || len(containers) != 0 {
		t.Fatalf("pre-admission wrote DB: %+v %v", containers, err)
	}
	// A registered non-codex mapping is not an adapter: submit still rejects it.
	seedLifecycleImage(t, store, "pi", "ghcr.io/example/pi-worker", "baseline-v2.15")
	_, _, err = creator.Submit(ctx, CreateRequest{Name: "pi", Framework: "pi"})
	if !errors.Is(err, ErrUnsupportedFramework) {
		t.Fatalf("pi unexpectedly admitted: %v", err)
	}
}

func TestWakeMissingMappingBeforeCAS(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "store.db")
	store, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedLifecycleImage(t, store, "codex", "ghcr.io/example/codex-worker", "baseline-v2.15")
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-released", Name: "released", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	// Simulate legacy/corrupt DB: public DELETE correctly blocks referenced maps.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "DELETE FROM framework_images WHERE framework = 'codex'"); err != nil {
		t.Fatal(err)
	}
	op := newImageStateOperator()
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if _, err := creator.RequestWake(ctx, "ctr-released"); !errors.Is(err, storage.ErrFrameworkImageUnavailable) {
		t.Fatalf("wake missing mapping: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-released")
	if err != nil || got.Status != "released" {
		t.Fatalf("CAS ran: %+v %v", got, err)
	}
	if _, writes := op.snapshot("ctr-released"); writes != 0 {
		t.Fatalf("operator writes=%d", writes)
	}
}

func TestAdoptImageMismatchWarnsWithoutMutatingMap(t *testing.T) {
	store := openLifecycleStore(t)
	spec := adoptSpec()
	spec.Image.Tag = "baseline-v2.14"
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	tok := &fakeTokenEnsurer{}
	if err := AdoptExisting(context.Background(), store, newImageStateOperator(), &fakeAdoptSource{fakeInspector{spec: spec}, tok}, spec.ContainerID, logger); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "纳管后将按全局映射收敛") || !strings.Contains(log.String(), "baseline-v2.15") {
		t.Fatalf("missing actual-image warning: %s", log.String())
	}
	image, err := store.GetFrameworkImage(context.Background(), "codex")
	if err != nil || image.Tag != "baseline-v2.15" {
		t.Fatalf("global mapping mutated: %+v %v", image, err)
	}
}

func TestAdoptMissingMappingBeforeOperatorOrToken(t *testing.T) {
	store := openUnmappedLifecycleStore(t)
	tok := &fakeTokenEnsurer{}
	err := AdoptExisting(context.Background(), store, newImageStateOperator(), &fakeAdoptSource{fakeInspector{spec: adoptSpec()}, tok}, "ctr-live", nil)
	if !errors.Is(err, storage.ErrFrameworkImageUnavailable) || tok.calls != 0 {
		t.Fatalf("adopt missing map touched source: %v calls=%d", err, tok.calls)
	}
	if _, err := store.GetContainer(context.Background(), "ctr-live"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("adopt wrote DB: %v", err)
	}
}

func openUnmappedLifecycleStore(t *testing.T) *storage.Store {
	t.Helper()
	store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
