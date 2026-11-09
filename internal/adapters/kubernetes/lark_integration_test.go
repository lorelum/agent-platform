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
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLarkCreationBindingRecoveryAndSharedSecretPurge(t *testing.T) {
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
	candidate := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/resident", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}}
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	input := func(id, configID string) *controlplane.CreateEnvironmentInput {
		return &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}, LarkConfigID: configID}
	}
	if _, _, err = store.CreateContainerIdempotent(ctx, input("unsupported", a.ID), "unsupported", "unsupported", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("unsupported creation accepted Lark binding: %v", err)
	}
	if _, err = store.GetContainer(ctx, "unsupported"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatal("rejected capability left a worker", err)
	}
	candidate.LarkVersion = connections.LarkVersion
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.CreateContainerIdempotent(ctx, input("disappeared", "lark-missing"), "disappeared", "disappeared", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("missing application accepted: %v", err)
	}
	if _, err = store.GetContainer(ctx, "disappeared"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatal("failed binding did not roll back worker creation", err)
	}
	env := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents", WorkerSecretName: "happy-secrets"}, nil)
	creator := controlplane.NewCreator(store, env, agentconfig.NewApplication(store, nil, env, nil, nil), agentconfig.NewCodexService(store), 0)
	creator.SetLarkService(service)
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
	create := func(id, configID string) {
		t.Helper()
		c, _, err := store.CreateContainerIdempotent(ctx, input(id, configID), id, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		var refs environment.K8sRefs
		if err = json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
			t.Fatal(err)
		}
		projection := environment.ConfigProjection{}
		if configID != "" {
			projection = environment.ConfigProjection{LarkConfigID: a.ID, LarkAppID: a.AppID, LarkBrand: a.Brand}
		}
		_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: "agents", Framework: "codex", Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, WorkerContent: true, LarkVersion: connections.LarkVersion, Config: projection, Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}})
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
		reconcile(id)
	}
	deployment := func(id string) *appsv1.Deployment {
		t.Helper()
		d, err := cs.AppsV1().Deployments("agents").Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	create("ctr-unbound", "")
	create("ctr-first", a.ID)
	create("ctr-second", a.ID)
	firstBefore, secondBefore := deployment("ctr-first"), deployment("ctr-second")
	var appSecretName string
	for i := range firstBefore.Spec.Template.Spec.Volumes {
		volume := &firstBefore.Spec.Template.Spec.Volumes[i]
		if volume.Name == "lark-app" && volume.Secret != nil {
			appSecretName = volume.Secret.SecretName
			if volume.Secret.DefaultMode == nil || *volume.Secret.DefaultMode != 0400 {
				t.Fatal("application Secret projection is not restricted")
			}
		}
	}
	projectedSecret, err := cs.CoreV1().Secrets("agents").Get(ctx, appSecretName, metav1.GetOptions{})
	if err != nil || projectedSecret.Labels["agentplatform.io/lark-config"] != a.ID {
		t.Fatal("creation did not project the selected application's Secret", err)
	}
	if _, err = operator.InspectWorker(ctx, "ctr-first"); !errors.Is(err, environment.ErrIncomplete) {
		t.Fatal("adoption guessed a Lark binding", err)
	}
	if _, replay, err := store.CreateContainerIdempotent(ctx, input("unused", b.ID), "ctr-first", "ctr-first", 0); err != nil || !replay {
		t.Fatal("creation replay failed", err)
	}
	selected, err := store.ContainerLarkConfig(ctx, "ctr-first")
	if err != nil || selected != a.ID {
		t.Fatal("replay rebound worker", selected, err)
	}
	if _, err = service.Save(ctx, a.ID, connections.LarkWrite{Name: "B in place", AppID: b.AppID, Brand: a.Brand, AppSecret: "synthetic-rejected"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("application identity changed: %v", err)
	}
	first, err := store.GetContainer(ctx, "ctr-first")
	if err != nil {
		t.Fatal(err)
	}
	previousRevision, err := secrets.LarkSecretRevision(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	renamed, err := service.Save(ctx, a.ID, connections.LarkWrite{Name: "renamed A", AppID: a.AppID, Brand: a.Brand, AppSecret: "synthetic-rotated"})
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != a.ID || !renamed.SecretSaved || !reflect.DeepEqual(renamed.Workers, []string{"ctr-first", "ctr-second"}) {
		t.Fatal("same-app update changed binding", renamed)
	}
	savedRevision, err := secrets.LarkSecretRevision(ctx, a.ID)
	if err != nil || savedRevision == "" || savedRevision == previousRevision {
		t.Fatal("same-app update did not replace the actual Secret generation", err)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Resource != "secrets" {
			t.Fatal("Secret update changed worker resources")
		}
	}
	for _, id := range []string{"ctr-unbound", "ctr-first", "ctr-second"} {
		reconcile(id)
	}
	if !reflect.DeepEqual(firstBefore.Spec.Template, deployment("ctr-first").Spec.Template) || !reflect.DeepEqual(secondBefore.Spec.Template, deployment("ctr-second").Spec.Template) {
		t.Fatal("same-app update changed worker template or authentication directory")
	}
	unchanged, err := store.GetContainer(ctx, "ctr-first")
	if err != nil || unchanged.DesiredRevision != first.DesiredRevision {
		t.Fatal("Secret update accepted maintenance", err)
	}
	if selected, err = store.ContainerLarkConfig(ctx, "ctr-unbound"); err != nil || selected != "" {
		t.Fatal("ordinary reconcile attached an unbound worker", selected, err)
	}
	candidate.LarkVersion = ""
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err = creator.UpdateCombination(ctx, "ctr-second", "downgrade", 0, true, ""); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("bound worker admitted a combination without Lark", err)
	}
	if err = store.SetContainerStatus(ctx, "ctr-first", "released"); err != nil {
		t.Fatal(err)
	}
	if err = cs.AppsV1().Deployments("agents").Delete(ctx, "ctr-first", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile("ctr-first")
	restored := deployment("ctr-first")
	if *restored.Spec.Replicas != 0 || !reflect.DeepEqual(firstBefore.Spec.Template.Spec.Volumes, restored.Spec.Template.Spec.Volumes) {
		t.Fatal("released replacement changed fixed projection, data or identity")
	}
	if err = env.Purge(ctx, "ctr-first"); err != nil {
		t.Fatal(err)
	}
	if err = service.Delete(ctx, a.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("last worker did not protect shared configuration and Secret", err)
	}
	if revision, err := secrets.LarkSecretRevision(ctx, a.ID); err != nil || revision != savedRevision {
		t.Fatal("purge or guarded delete removed shared Secret", err)
	}
	if !reflect.DeepEqual(secondBefore.Spec.Template, deployment("ctr-second").Spec.Template) {
		t.Fatal("purge disturbed another worker")
	}
	if err = store.SetContainerStatus(ctx, "ctr-second", "released"); err != nil {
		t.Fatal(err)
	}
	if err = env.Purge(ctx, "ctr-second"); err != nil {
		t.Fatal(err)
	}
	if err = service.Delete(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if revision, err := secrets.LarkSecretRevision(ctx, a.ID); err != nil || revision != "" {
		t.Fatal("unreferenced Secret was not deleted", err)
	}
}
