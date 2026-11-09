package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLarkSharedApplicationAndExplicitWorkerIsolation(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "lark.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cs := fake.NewClientset()
	operator, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	secrets := k8s.NewLarkSecrets(operator)
	service := connections.NewLark(store, secrets, nil)
	a, err := service.Save(ctx, "", connections.LarkWrite{Name: "A", AppID: "cli_appA", Brand: "feishu", AppSecret: "synthetic-first"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := service.Save(ctx, "", connections.LarkWrite{Name: "B", AppID: "cli_appB", Brand: "feishu", AppSecret: "synthetic-other"})
	if err != nil {
		t.Fatal(err)
	}
	candidate := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/resident", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}, LarkVersion: connections.LarkVersion}
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	env := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents", WorkerSecretName: "happy-secrets"}, nil)
	creator := controlplane.NewCreator(store, env, agentconfig.NewApplication(store, nil, env, nil, nil), agentconfig.NewCodexService(store), 0)
	creator.SetLarkService(service)
	app := controlplane.LarkApplication{Configs: service, Store: store, Environment: env}
	reconcile := func(id string) {
		t.Helper()
		c, err := store.GetContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		unlock := env.Lock(id)
		defer unlock()
		if err = env.Reconcile(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"ctr-first", "ctr-second"} {
		c, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}}, id, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		var refs environment.K8sRefs
		if err = json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
			t.Fatal(err)
		}
		_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: "agents", Framework: "codex", Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, WorkerContent: true, LarkVersion: connections.LarkVersion, Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}})
		if err != nil {
			t.Fatal(err)
		}
		refs.Complete = true
		if err = store.SetK8sRefs(ctx, id, refs); err != nil {
			t.Fatal(err)
		}
		if err = store.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
		c, err = store.GetContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = app.Select(ctx, id, a.ID, c.DesiredRevision, false); !errors.Is(err, apperr.ErrConflict) {
			t.Fatalf("implicit maintenance accepted: %v", err)
		}
		if _, err = app.Select(ctx, id, a.ID, c.DesiredRevision, true); err != nil {
			t.Fatal(err)
		}
		reconcile(id)
	}
	secondBefore, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-second", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Save(ctx, a.ID, connections.LarkWrite{Name: "B in place", AppID: b.AppID, Brand: a.Brand, AppSecret: "synthetic-rejected"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("application identity changed: %v", err)
	}
	if err = service.Delete(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("referenced config/Secret deleted: %v", err)
	}
	if err = store.DeleteLarkConfig(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stored worker reference did not protect A independently of live resources: %v", err)
	}
	first, err := store.GetContainer(ctx, "ctr-first")
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := service.Save(ctx, a.ID, connections.LarkWrite{Name: "renamed A", AppID: a.AppID, Brand: a.Brand, AppSecret: "synthetic-rotated"})
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != a.ID || renamed.AppID != a.AppID || renamed.SecretRevision == a.SecretRevision || !reflect.DeepEqual(renamed.Workers, []string{"ctr-first", "ctr-second"}) {
		t.Fatal("same-app Secret update changed identity or selection", renamed)
	}
	unchanged, _ := store.GetContainer(ctx, "ctr-first")
	if unchanged.DesiredRevision != first.DesiredRevision {
		t.Fatal("Secret save accepted worker maintenance")
	}
	if _, err = app.Select(ctx, "ctr-first", b.ID, first.DesiredRevision-1, true); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	if _, err = app.Select(ctx, "ctr-first", b.ID, first.DesiredRevision, true); err != nil {
		t.Fatal(err)
	}
	reconcile("ctr-first")
	reconcile("ctr-second")
	selected, err := store.ContainerLarkConfig(ctx, "ctr-second")
	if err != nil || selected != a.ID {
		t.Fatal("other worker selection changed", selected, err)
	}
	secondAfter, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-second", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(secondBefore.Spec.Template, secondAfter.Spec.Template) {
		t.Fatal("other worker native authentication directory or projection changed")
	}
	firstAfter, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-first", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range firstAfter.Spec.Template.Spec.Volumes {
		if v.Name == "lark-app" {
			found = v.Secret != nil && v.Secret.SecretName == b.ID+"-app" && v.Secret.DefaultMode != nil && *v.Secret.DefaultMode == 0400
		}
	}
	if !found {
		t.Fatal("explicit switch did not project B Secret")
	}
	if err = service.Delete(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("last reference did not protect A: %v", err)
	}
	revision, err := secrets.LarkSecretRevision(ctx, a.ID)
	if err != nil || revision != renamed.SecretRevision {
		t.Fatal("referenced Secret was deleted or changed", err)
	}
	second, err := store.GetContainer(ctx, "ctr-second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.Select(ctx, second.ID, b.ID, second.DesiredRevision, true); err != nil {
		t.Fatal(err)
	}
	if err = service.Delete(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("pending old template did not protect A: %v", err)
	}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-second", Labels: secondBefore.Spec.Template.Labels}, Spec: secondBefore.Spec.Template.Spec}
	if _, err = cs.CoreV1().Pods("agents").Create(ctx, oldPod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile("ctr-second")
	if err = service.Delete(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("old Pod did not protect A after template replacement: %v", err)
	}
	if err = cs.CoreV1().Pods("agents").Delete(ctx, oldPod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = service.Delete(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if revision, err = secrets.LarkSecretRevision(ctx, a.ID); err != nil || revision != "" {
		t.Fatal("unreferenced A Secret was not removed", err)
	}
}
