package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestResidentObservationBindsTargetPodAndIPCAndReportsReleasedDrift(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clientset := fake.NewClientset()
	operator, err := k8s.NewClientWithClientset(clientset, "agents")
	if err != nil {
		t.Fatal(err)
	}
	target := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/base", Tag: "baseline-v2.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex", Tag: "baseline-v2.0"}}}
	ompImage := environment.ResidentImage{Repository: "ghcr.io/example/omp", Tag: "baseline-v2.0"}
	target.Agents["omp"] = ompImage
	ompReference := ompImage.Repository + ":" + ompImage.Tag
	labels := map[string]string{k8s.LabelManagedBy: k8s.ManagedByValue, k8s.LabelContainerID: "resident", k8s.LabelWorker: "resident"}
	controller := true
	one := int32(1)
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "codex", Image: "ghcr.io/example/base:baseline-v2.0"}}, InitContainers: []corev1.Container{{Name: "codex-assets", Image: "ghcr.io/example/codex:baseline-v2.0"}}}
	spec.Volumes = []corev1.Volume{{Name: "omp-program", VolumeSource: corev1.VolumeSource{
		Image: &corev1.ImageVolumeSource{Reference: ompReference, PullPolicy: corev1.PullIfNotPresent},
	}}}
	spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
		Name: "omp-program", MountPath: "/opt/agents/omp", SubPath: "opt/agent-assets/omp", ReadOnly: true,
	}}
	copyMount := corev1.VolumeMount{Name: "codex-program", MountPath: "/opt/agents/codex"}
	spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{copyMount}
	copyMount.ReadOnly = true
	spec.Containers[0].VolumeMounts = append(spec.Containers[0].VolumeMounts, copyMount)
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: copyMount.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "resident", Namespace: "agents", UID: "dep", Labels: labels, Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: spec}}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2}}
	set := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "resident-rs", Namespace: "agents", UID: "rs", Labels: labels, OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: "dep", Controller: &controller}}}}
	refs, err := json.Marshal(environment.K8sRefs{Deployment: "resident", Complete: true, Combination: &target})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "resident", Name: "resident", Framework: "codex", Status: "running", K8sRefsJSON: string(refs)}); err != nil {
		t.Fatal(err)
	}
	env := environment.NewService(store, operator, nil, nil, "agents", nil)
	if _, err := env.ObserveResident(ctx, "resident", "", false); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("missing running Deployment must remain an observation error: %v", err)
	}
	t.Run("creating-before-deployment", func(t *testing.T) {
		if err := store.SetContainerStatus(ctx, "resident", "creating"); err != nil {
			t.Fatal(err)
		}
		result, err := env.ObserveResident(ctx, "resident", "", false)
		if err != nil || result.State != "accepted" || result.Pods == nil || len(result.Pods) != 0 || result.TemplateMatches || result.RuntimeMatches {
			t.Fatalf("expected pending evidence before Deployment creation: %+v, %v", result, err)
		}
	})
	if err := store.SetContainerStatus(ctx, "resident", "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.AppsV1().Deployments("agents").Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "resident-pod", Namespace: "agents", UID: "new-pod", Labels: labels, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: "rs", Controller: &controller}}}, Spec: spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "codex", ImageID: "sha256:base", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}, InitContainerStatuses: []corev1.ContainerStatus{{Name: "codex-assets", ImageID: "sha256:asset", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}}}
	t.Run("new-pod-during-observation", func(t *testing.T) {
		// The controller creates the ReplicaSet, then its Pod, between API reads.
		injected := false
		clientset.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if injected {
				return false, nil, nil
			}
			injected = true
			if err := clientset.Tracker().Create(appsv1.SchemeGroupVersion.WithResource("replicasets"), set, "agents"); err != nil {
				return true, nil, err
			}
			if err := clientset.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), pod, "agents"); err != nil {
				return true, nil, err
			}
			return false, nil, nil
		})
		defer clientset.CoreV1().Pods("agents").Delete(ctx, pod.Name, metav1.DeleteOptions{})
		result, err := env.ObserveResident(ctx, "resident", "new-pod", true)
		if err != nil || result.State != "complete" || len(result.Pods) != 1 || result.Pods[0].UID != "new-pod" {
			t.Fatalf("new controller-owned Pod was not observed: %+v, %v", result, err)
		}
	})
	for _, tc := range []struct {
		name, image, ipc, status, state string
		foreign                         bool
	}{
		{"old-omp-image", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "updating", false},
		{"wrong-omp-mount", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "updating", false},
		{"writable-codex-copy", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "updating", false},
		{"old-ready-pod", "ghcr.io/example/base:baseline-v1.0", "new-pod", "running", "updating", false},
		{"old-ipc", "ghcr.io/example/base:baseline-v2.0", "old-pod", "running", "updating", false},
		{"matching-runtime", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "complete", false},
		{"image-not-running", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "updating", false},
		{"released-still-has-pod", "ghcr.io/example/base:baseline-v1.0", "new-pod", "released", "released", false},
		{"foreign-pod", "ghcr.io/example/base:baseline-v2.0", "new-pod", "running", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := pod.DeepCopy()
			if tc.name == "image-not-running" {
				pod.Spec.InitContainers = nil
				pod.Spec.Volumes[1].VolumeSource = corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: target.Agents["codex"].Reference()}}
				pod.Spec.Containers[0].VolumeMounts[1].SubPath = "opt/agent-assets/codex"
				pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
			}
			pod.Spec.Containers[0].Image = tc.image
			pod.Spec.Containers[0].VolumeMounts[1].ReadOnly = tc.name != "writable-codex-copy"
			pod.Spec.Volumes[0].Image.Reference = ompReference
			pod.Spec.Containers[0].VolumeMounts[0].SubPath = "opt/agent-assets/omp"
			if tc.name == "old-omp-image" {
				pod.Spec.Volumes[0].Image.Reference = ompImage.Repository + ":baseline-v1.0"
			}
			if tc.name == "wrong-omp-mount" {
				pod.Spec.Containers[0].VolumeMounts[0].SubPath = ""
			}
			if tc.foreign {
				pod.OwnerReferences[0].UID = "foreign-rs"
			}
			if _, err := clientset.CoreV1().Pods("agents").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			defer clientset.CoreV1().Pods("agents").Delete(ctx, pod.Name, metav1.DeleteOptions{})
			if err := store.SetContainerStatus(ctx, "resident", tc.status); err != nil {
				t.Fatal(err)
			}
			clientset.ClearActions()
			result, err := env.ObserveResident(ctx, "resident", tc.ipc, true)
			if tc.foreign {
				if err == nil {
					t.Fatal("foreign Pod accepted as evidence")
				}
				return
			}
			if err != nil || result.State != tc.state {
				t.Fatal("incorrect observed update result", result, err)
			}
			if tc.name == "image-not-running" && (len(result.Pods) != 1 || !result.Pods[0].Target || result.Pods[0].Initialized || result.RuntimeMatches || result.Pods[0].Images["codex-assets"] != target.Agents["codex"].Reference()) {
				t.Fatalf("pending image volume misclassified: %+v", result)
			}
			if tc.name == "matching-runtime" && result.Pods[0].Images["omp-assets"] != ompReference {
				t.Fatalf("observed images omit mounted OMP assets: %+v", result.Pods)
			}
			if tc.status == "released" && (len(result.Pods) != 1 || result.ReadyPods != 1 || result.Reason != "scale_down_not_observed" || result.DesiredReplicas != 1) {
				t.Fatal("released record hid actual running Pod", result)
			}
			for _, action := range clientset.Actions() {
				if action.GetVerb() != "get" && action.GetVerb() != "list" {
					t.Fatal("observation mutated resources", action)
				}
			}
		})
	}
}
