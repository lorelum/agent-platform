package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type larkRuntimeGate struct {
	busy   bool
	status func(context.Context, string, string) (json.RawMessage, error)
}

func (r *larkRuntimeGate) Call(ctx context.Context, worker string, method string, params any) (json.RawMessage, error) {
	if p, ok := params.(map[string]any); method == "lark/status" && ok && p["revision"] == nil {
		return json.Marshal(map[string]bool{"supported": true, "busy": r.busy})
	}
	if method == "lark/status" && r.status != nil {
		return r.status(ctx, worker, params.(map[string]any)["revision"].(string))
	}
	return nil, errors.New("runtime disconnected")
}

func TestLarkCreationBindingRecoveryAndSharedSecretPurge(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "lark.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	acceptedCatalog, err := json.Marshal(codex.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset()
	operator, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	secrets := k8s.NewLarkSecrets(operator)
	runtime := &larkRuntimeGate{}
	service := connections.NewLark(store, secrets, runtime)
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
	input := func(id, configID string) *usecase.CreateEnvironmentInput {
		return &usecase.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(acceptedCatalog), ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}, LarkConfigID: configID}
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
	env := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents"}, nil)
	configApp := agentconfig.NewApplication(store, nil, env, nil, nil)
	creator := usecase.NewCreator(usecase.CreatorDeps{
		Store:       store,
		Environment: env,
		AgentConfig: configApp,
		Lark:        service,
	})
	service.SetEnvironment(usecase.ContentFacts{Environment: env})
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
		if _, err = service.Project(ctx, id); err != nil {
			t.Fatal(err)
		}
		projection := environment.ConfigProjection{}
		_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: "agents", Framework: "codex", SecretRefs: []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: id + "-paseo-password", Key: "password"}}, Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, WorkerContent: true, LarkVersion: connections.LarkVersion, Config: projection, Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}})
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
	if err != nil || projectedSecret.Labels["agentplatform.io/container-id"] != "ctr-first" || string(projectedSecret.Data["app-secret"]) != "synthetic-first" {
		t.Fatal("creation did not supply a worker-owned derived Secret", err)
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
	runtime.busy = true
	if _, err = service.Inject(ctx, "ctr-first", b.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("pending login allowed switch", err)
	}
	runtime.busy = false
	rejectDelivery := true
	cs.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		secret := action.(k8stesting.UpdateAction).GetObject().(*corev1.Secret)
		if rejectDelivery && secret.Name == "ctr-first-lark" {
			rejectDelivery = false
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), secret.Name, errors.New("delivery rejected"))
		}
		return false, nil, nil
	})
	result, err := service.Inject(ctx, "ctr-first", b.ID)
	if err != nil || result.ConfigID != b.ID || result.Delivery != "failed" {
		t.Fatal("accepted B was lost or falsely confirmed", result, err)
	}
	if selected, err := store.ContainerLarkConfig(ctx, "ctr-first"); err != nil || selected != b.ID {
		t.Fatal("B not durably accepted", selected, err)
	}
	service = connections.NewLark(store, secrets, runtime)
	service.SetEnvironment(usecase.ContentFacts{Environment: env})
	creator = usecase.NewCreator(usecase.CreatorDeps{
		Store:       store,
		Environment: env,
		AgentConfig: configApp,
		Lark:        service,
	})
	reconcile("ctr-first")
	state, err := service.Native(ctx, "ctr-first", "status", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var observed struct {
		Selection connections.LarkConfig `json:"selection"`
		Delivery  string                 `json:"delivery"`
	}
	if json.Unmarshal(state, &observed) != nil || observed.Selection.ID != b.ID || observed.Delivery != "unknown" {
		t.Fatal("runtime disconnect erased accepted B", string(state))
	}
	first, err := store.GetContainer(ctx, "ctr-first")
	if err != nil {
		t.Fatal(err)
	}
	var oldRefs environment.K8sRefs
	if err := json.Unmarshal([]byte(first.K8sRefsJSON), &oldRefs); err != nil {
		t.Fatal(err)
	}
	oldRefs.LarkDeliveryVersion = ""
	oldJSON, err := json.Marshal(oldRefs)
	if err != nil {
		t.Fatal(err)
	}
	old := environment.Container{ID: "ctr-old-layout", Name: "old-layout", Framework: "codex", Status: "running", K8sRefsJSON: string(oldJSON)}
	if err := store.RegisterEnvironment(ctx, &old); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := env.Reconcile(ctx, old); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("old layout was implicitly migrated", err)
	}
	if len(cs.Actions()) != 0 {
		t.Fatal("old layout reconciliation mutated cluster resources")
	}
	cs.ClearActions()
	checks := 0
	runtime.status = func(callCtx context.Context, worker, revision string) (json.RawMessage, error) {
		checks++
		if checks == 1 {
			return json.RawMessage(`{"revision":"old","delivery":"unknown"}`), nil
		}
		if deadline, ok := callCtx.Deadline(); !ok || time.Until(deadline) <= 2*time.Second {
			t.Fatal("projection wait truncated the native auth status deadline")
		}
		return json.Marshal(map[string]string{"revision": revision, "delivery": "succeeded", "adoption": "failed"})
	}
	renamed, err := service.Save(ctx, a.ID, connections.LarkWrite{Name: "renamed A", AppID: a.AppID, Brand: a.Brand, AppSecret: "synthetic-rotated"})
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != a.ID || !renamed.SecretSaved || !reflect.DeepEqual(renamed.Workers, []string{"ctr-second"}) {
		t.Fatal("same-app update changed binding", renamed)
	}
	if checks != 2 || len(renamed.Deliveries) != 1 || renamed.Deliveries[0].Delivery != "succeeded" || renamed.Deliveries[0].Adoption != "failed" {
		t.Fatalf("delivery after revision change: %+v, checks=%d", renamed.Deliveries, checks)
	}
	runtime.status = nil
	savedSecret, err := cs.CoreV1().Secrets("agents").Get(ctx, appSecretName, metav1.GetOptions{})
	if err != nil || string(savedSecret.Data["app-secret"]) != "synthetic-other" {
		t.Fatal("A rotation replaced worker B's credential", err)
	}
	secondSecret, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-second-lark", metav1.GetOptions{})
	if err != nil || string(secondSecret.Data["app-secret"]) != "synthetic-rotated" {
		t.Fatal("A rotation did not reach its remaining worker", err)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Resource != "secrets" && !action.Matches("list", "pods") {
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
	if result, err := service.Inject(ctx, "ctr-first", ""); err != nil || result.ConfigID != "" || result.Delivery != "unknown" {
		t.Fatal("clear was lost or falsely confirmed", result, err)
	}
	cleared, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-first-lark", metav1.GetOptions{})
	if err != nil || len(cleared.Data["app-secret"]) != 0 {
		t.Fatal("removal retained credential supply", err)
	}
	if _, err = service.Inject(ctx, "ctr-first", a.ID); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	runtime.status = func(_ context.Context, worker, revision string) (json.RawMessage, error) {
		counts[worker]++
		return json.RawMessage(`{"revision":"old","delivery":"unknown"}`), nil
	}
	rotation, err := service.Save(ctx, a.ID, connections.LarkWrite{Name: "renamed A", AppID: a.AppID, Brand: a.Brand, AppSecret: "synthetic-refresh"})
	if err != nil || len(rotation.Deliveries) != 2 || counts[rotation.Workers[0]] < 2 || counts[rotation.Workers[1]] != 1 {
		t.Fatalf("shared budget: %v %v", counts, err)
	}
	for _, d := range rotation.Deliveries {
		if d.Reason != "projection-unconfirmed" {
			t.Fatalf("stale projection: %+v", d)
		}
	}
	clear(counts)
	for _, id := range rotation.Workers {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id, ResourceVersion: "12", Labels: map[string]string{
			k8s.LabelManagedBy: k8s.ManagedByValue, k8s.LabelWorker: id, k8s.LabelContainerID: id,
		}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if _, err := cs.CoreV1().Pods("agents").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	denied := 0
	cs.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		denied++
		return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), action.(k8stesting.PatchAction).GetName(), errors.New("read only"))
	})
	rotation, err = service.Save(ctx, a.ID, connections.LarkWrite{Name: "renamed A", AppID: a.AppID, Brand: a.Brand, AppSecret: "synthetic-denied"})
	if err != nil || len(rotation.Deliveries) != 2 || denied != 2 || counts["ctr-first"] != 1 || counts["ctr-second"] != 1 {
		t.Fatalf("forbidden patch: %d, status calls=%v err=%v", denied, counts, err)
	}
	for _, id := range rotation.Workers {
		if err := cs.CoreV1().Pods("agents").Delete(ctx, id, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	runtime.status = nil
	candidate.LarkVersion = ""
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err = creator.UpdateCombination(ctx, "ctr-second", "downgrade", 0, candidate); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("bound worker admitted a combination without Lark", err)
	}
	if err = store.SetContainerStatus(ctx, "ctr-first", "released"); err != nil {
		t.Fatal(err)
	}
	releasedState, err := service.Native(ctx, "ctr-first", "status", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(releasedState, &observed) != nil || observed.Selection.ID != a.ID || observed.Delivery != "unknown" {
		t.Fatal("released worker lost accepted choice", string(releasedState))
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
	if saved, err := secrets.HasLarkSecret(ctx, a.ID); err != nil || !saved {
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
	if saved, err := secrets.HasLarkSecret(ctx, a.ID); err != nil || saved {
		t.Fatal("unreferenced Secret was not deleted", err)
	}
}
