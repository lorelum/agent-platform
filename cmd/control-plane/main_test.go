package main

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/pressly/goose/v3"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// Test-only replica adapter uses the official fake's real object state and errors.
// Unused WorkerOperator operations are intentionally not implemented; calling them fails.
// Full production operator behavior is covered in internal/k8s client tests.
type replicaOperator struct {
	k8s.WorkerOperator
	cs        *fake.Clientset
	cycleDone chan struct{}
}

func (o *replicaOperator) Reconcile(ctx context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	dep, err := o.cs.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		return k8s.ReconcileResult{}, err
	}
	changed := dep.Spec.Replicas == nil || *dep.Spec.Replicas != *spec.Replicas
	if changed {
		dep.Spec.Replicas = spec.Replicas
		if _, err := o.cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return k8s.ReconcileResult{}, err
		}
	}
	return k8s.ReconcileResult{Changed: changed}, nil
}

func (o *replicaOperator) Scale(ctx context.Context, refs k8s.ObjectRefs, to int32) error {
	dep, err := o.cs.AppsV1().Deployments(refs.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		return err
	}
	dep.Spec.Replicas = &to
	_, err = o.cs.AppsV1().Deployments(refs.Namespace).Update(ctx, dep, metav1.UpdateOptions{})
	return err
}

func (o *replicaOperator) ListManaged(ctx context.Context) ([]k8s.ObjectRefs, error) {
	list, err := o.cs.AppsV1().Deployments("agents").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	refs := make([]k8s.ObjectRefs, 0, len(list.Items))
	for _, dep := range list.Items {
		refs = append(refs, k8s.ObjectRefs{Namespace: "agents", ContainerID: dep.Name, Deployment: dep.Name})
	}
	o.cycleDone <- struct{}{}
	return refs, nil
}

func TestProductionBackgroundAfterIdlePolicyUpgrade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(os.DirFS("../../internal/storage"))
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 8); err != nil {
		t.Fatal(err)
	}
	// An enabled legacy policy on an old running worker must lose all authority.
	if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status,idle_policy_json,created_at,updated_at) VALUES('worker-id','display-name','codex','running','{"exempt":false,"idleForMinutes":1}','2020-01-01 00:00:00','2020-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO audit_logs(id,who,action,target,detail_json) VALUES('historical','system','container.idle.blocked','container:worker-id','{"field":"turns"}')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	one := int32(1)
	cs := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "worker-id", Namespace: "agents"}, Spec: appsv1.DeploymentSpec{Replicas: &one}})
	operator := &replicaOperator{cs: cs, cycleDone: make(chan struct{}, 1)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	creator := lifecycle.NewCreator(store, operator, nil, nil, &config.Config{K8sNamespace: "agents"}, logger)
	// Run exactly the production background entry; wait for an observed completed
	// reconcile cycle, never use sleep as a claim about arbitrary idle durations.
	runCycle := func() {
		t.Helper()
		cycleCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); runLifecycleBackground(cycleCtx, creator, logger) }()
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
	var reads int
	for _, action := range cs.Actions() {
		if action.Matches("get", "deployments") {
			reads++
		}
		if update, ok := action.(ktesting.UpdateAction); ok {
			if dep, ok := update.GetObject().(*appsv1.Deployment); ok && dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0 {
				t.Fatal("automatic background requested Scale 0")
			}
		}
	}
	if reads < 3 {
		t.Fatalf("expected repeated real fake reads, got %d", reads)
	}
	// Positive control: explicitly released desired state must still repair 1=>0.
	if ok, err := store.ConditionalRelease(ctx, "worker-id"); err != nil || !ok {
		t.Fatalf("manual desired release: %v %v", ok, err)
	}
	runCycle()
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "worker-id", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatal("released replica drift was not repaired")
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
