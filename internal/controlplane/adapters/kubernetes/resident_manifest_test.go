package k8s

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func testManifestWithThirdImageVolumeAgent(t *testing.T, allowAdopt bool) residentagents.Manifest {
	t.Helper()
	entries := append(residentagents.Default().Agents(), residentagents.Agent{
		ID:          "agy",
		DisplayName: "AGY",
		ImageName:   "agy-assets",
		Delivery: residentagents.Delivery{
			Mode:         residentagents.DeliveryImageVolume,
			VolumeName:   "agy-program",
			MountPath:    "/opt/agents/agy",
			ImageSubPath: "opt/agent-assets/agy",
		},
		StateVolume: &residentagents.StateVolume{
			Role:           "agy-state",
			ClaimSuffix:    "-agy-state",
			MountPath:      "/var/lib/agy-state",
			DefaultStorage: "2Gi",
		},
		AssemblyCapabilities: residentagents.AssemblyCapabilities{Instructions: true, MCP: true, Plugins: false},
		AllowAdopt:           allowAdopt,
	})
	m, err := residentagents.New(entries)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestValidateManifestForKubernetesRejectsInvalidResources(t *testing.T) {
	if err := validateManifestForKubernetes(residentagents.Default()); err != nil {
		t.Fatalf("default manifest rejected: %v", err)
	}
	badStorage, err := residentagents.New([]residentagents.Agent{{
		ID:          "agy",
		DisplayName: "AGY",
		ImageName:   "agy-assets",
		Delivery: residentagents.Delivery{
			Mode:         residentagents.DeliveryImageVolume,
			VolumeName:   "agy-program",
			MountPath:    "/opt/agents/agy",
			ImageSubPath: "opt/agent-assets/agy",
		},
		StateVolume: &residentagents.StateVolume{
			Role:           "agy-state",
			ClaimSuffix:    "-agy-state",
			MountPath:      "/var/lib/agy-state",
			DefaultStorage: "not-a-quantity",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateManifestForKubernetes(badStorage); !errors.Is(err, environment.ErrInvalidSpec) {
		t.Fatalf("bad defaultStorage err = %v, want ErrInvalidSpec", err)
	}
	reservedVol, err := residentagents.New([]residentagents.Agent{{
		ID:          "agy",
		DisplayName: "AGY",
		ImageName:   "agy-assets",
		Delivery: residentagents.Delivery{
			Mode:         residentagents.DeliveryImageVolume,
			VolumeName:   "omp-config",
			MountPath:    "/opt/agents/agy",
			ImageSubPath: "opt/agent-assets/agy",
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateManifestForKubernetes(reservedVol); !errors.Is(err, environment.ErrInvalidSpec) {
		t.Fatalf("reserved volume conflict err = %v, want ErrInvalidSpec", err)
	}
}

func TestDualImageVolumeAgentReconcileObserveAndReverseClaims(t *testing.T) {
	ctx := t.Context()
	manifest := testManifestWithThirdImageVolumeAgent(t, false)
	c, cs := newFakeOperator(t)
	c.manifest = manifest

	models := []byte("providers: {}\n")
	modelsStore, err := NewOMPSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	spec := bridgeProjectionTestSpec()
	spec.Bridge = nil
	spec.CustomEnabled = false
	delete(spec.AgentImages, "codex")
	spec.Framework = "omp"
	spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
	wantOMPImage := imageReference(spec.AgentImages["omp"])
	spec.AgentImages["agy"] = environment.ImageSpec{
		Repository: "ghcr.io/lorelum/agent-platform/agy-assets",
		Tag:        "baseline-v1.0",
	}
	if _, err := modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
		t.Fatal(err)
	}

	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	spec.ExistingRefs = &refs

	// Verify reverse role extraction matches CreationRefsWith for the third agent.
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reverseRoles, err := residentVolumeClaimsWith(manifest, dep.Spec.Template.Spec)
	if err != nil {
		t.Fatalf("residentVolumeClaimsWith: %v", err)
	}
	createdRefs, err := environment.CreationRefsWith(manifest, spec.ContainerID, environment.ResidentCombination{
		Base: environment.ResidentImage(spec.Image),
		Agents: map[string]environment.ResidentImage{
			"omp": environment.ResidentImage(spec.AgentImages["omp"]),
			"agy": environment.ResidentImage(spec.AgentImages["agy"]),
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if reverseRoles["agy-state"] != createdRefs.VolumeClaims["agy-state"] || reverseRoles["omp-state"] != createdRefs.VolumeClaims["omp-state"] {
		t.Fatalf("reverse roles %+v do not match creation claims %+v", reverseRoles, createdRefs.VolumeClaims)
	}

	// Preserve an unmanaged scratch volume/mount and an unmanaged image volume/mount across image updates.
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes,
		corev1.Volume{
			Name:         "custom-scratch",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		corev1.Volume{
			Name:         "extra-tool-image",
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "ghcr.io/example/extra-tool:v1"}},
		},
	)
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
		corev1.VolumeMount{
			Name:      "custom-scratch",
			MountPath: "/tmp/custom-scratch",
		},
		corev1.VolumeMount{
			Name:      "extra-tool-image",
			MountPath: "/opt/extra-tool",
			ReadOnly:  true,
		},
	)
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Update ONLY the third agent image and run a real Reconcile.
	spec.AgentImages["agy"] = environment.ImageSpec{
		Repository: "ghcr.io/lorelum/agent-platform/agy-assets",
		Tag:        "baseline-v2.0",
	}
	res, err := c.Reconcile(ctx, spec)
	if err != nil || !res.Changed {
		t.Fatalf("Reconcile third agent image update: res=%+v err=%v", res, err)
	}

	updatedDep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	agyVol := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "agy-program")
	ompVol := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "omp-program")
	if agyVol == nil || agyVol.Image == nil || agyVol.Image.Reference != "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v2.0" {
		t.Fatalf("agy-program image volume not updated: %+v", agyVol)
	}
	if ompVol == nil || ompVol.Image == nil || ompVol.Image.Reference != wantOMPImage {
		t.Fatalf("omp-program unexpectedly changed: got %+v, want %q", ompVol, wantOMPImage)
	}
	if volumeByName(updatedDep.Spec.Template.Spec.Volumes, "custom-scratch") == nil {
		t.Fatal("unmanaged scratch volume was dropped on reconcile")
	}
	if extra := volumeByName(updatedDep.Spec.Template.Spec.Volumes, "extra-tool-image"); extra == nil || extra.Image == nil {
		t.Fatalf("unmanaged image volume was dropped while leaving a dangling mount: %+v", extra)
	}

	// Second Reconcile must converge with zero changes.
	res2, err := c.Reconcile(ctx, spec)
	if err != nil || res2.Changed {
		t.Fatalf("second Reconcile unexpectedly drifted: res=%+v err=%v", res2, err)
	}

	// ObserveResident must match both image volumes and report both images.
	updatedDep.Generation = 2
	updatedDep.Status.ObservedGeneration = 2
	updatedDep.UID = types.UID("dep-uid-1")
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, updatedDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      refs.Deployment + "-rs",
			Namespace: spec.Namespace,
			UID:       types.UID("rs-uid-1"),
			Labels:    updatedDep.Labels,
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "Deployment",
				UID:        updatedDep.UID,
				Controller: boolPtr(true),
			}},
		},
		Spec: appsv1.ReplicaSetSpec{Template: updatedDep.Spec.Template},
	}
	if _, err := cs.AppsV1().ReplicaSets(spec.Namespace).Create(ctx, rs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      refs.Deployment + "-pod",
			Namespace: spec.Namespace,
			UID:       types.UID("pod-uid-1"),
			Labels:    updatedDep.Labels,
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "ReplicaSet",
				UID:        rs.UID,
				Controller: boolPtr(true),
			}},
		},
		Spec: updatedDep.Spec.Template.Spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "codex",
				Ready:   true,
				ImageID: "sha256:base",
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods(spec.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	target := &environment.ResidentCombination{
		Base: environment.ResidentImage(spec.Image),
		Agents: map[string]environment.ResidentImage{
			"omp": environment.ResidentImage(spec.AgentImages["omp"]),
			"agy": environment.ResidentImage(spec.AgentImages["agy"]),
		},
	}
	obs, err := c.ObserveResident(ctx, spec.ContainerID, refs, target, nil)
	if err != nil {
		t.Fatalf("ObserveResident: %v", err)
	}
	if !obs.TemplateMatches || len(obs.Pods) != 1 || !obs.Pods[0].Target {
		t.Fatalf("ObserveResident did not match dual image-volume target: %+v", obs)
	}
	if obs.Pods[0].Images["agy-assets"] != "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v2.0" ||
		obs.Pods[0].Images["omp-assets"] != wantOMPImage {
		t.Fatalf("observed images missing dual image-volume entries: %+v", obs.Pods[0].Images)
	}

	// Tamper live mounted PVC identity -> Resume must reject with ErrSpecDrift.
	tampered := updatedDep.DeepCopy()
	volumeByName(tampered.Spec.Template.Spec.Volumes, "agy-state").PersistentVolumeClaim.ClaimName = "wrong-agy-pvc"
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, tampered, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("Resume with tampered third agent PVC err = %v, want ErrSpecDrift", err)
	}

	// Restore valid Deployment mount, then delete required third agent PVC -> ErrObjectNotFound (no empty PVC recreated).
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, updatedDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Delete(ctx, refs.VolumeClaims["agy-state"], metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("Resume with deleted third agent PVC err = %v, want ErrObjectNotFound", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, refs.VolumeClaims["agy-state"], metav1.GetOptions{}); err == nil {
		t.Fatal("Resume recreated deleted third agent PVC")
	}
}

func TestInspectWorkerRejectsUnadoptableThirdAgentWithoutOtherBlockers(t *testing.T) {
	ctx := t.Context()
	manifest := testManifestWithThirdImageVolumeAgent(t, false)

	// Baseline: clean adoptable Codex-only fixture passes InspectWorker,
	// and an unmounted image volume matching codex-program must not fabricate Codex assets.
	baseClient, baseCS := seedLiveWorker(t)
	baseClient.manifest = manifest
	baseDep, err := baseCS.AppsV1().Deployments("agents").Get(ctx, "ctr-live", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	baseDep.Spec.Template.Spec.Volumes = append(baseDep.Spec.Template.Spec.Volumes, corev1.Volume{
		Name:         "codex-program",
		VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "ghcr.io/lorelum/agent-platform/codex-assets:baseline-v1.0"}},
	})
	if _, err := baseCS.AppsV1().Deployments("agents").Update(ctx, baseDep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	baseSpec, err := baseClient.InspectWorker(ctx, "ctr-live")
	if err != nil {
		t.Fatalf("baseline adoptable Codex-only fixture unexpectedly rejected: %v", err)
	}
	if _, fabricated := baseSpec.AgentImages["codex"]; fabricated {
		t.Fatalf("InspectWorker fabricated codex asset from unmounted/mismatched image volume: %+v", baseSpec.AgentImages)
	}

	for _, tc := range []struct {
		name      string
		addState  bool
		addVolume bool
	}{
		{"full-mounts", true, true},
		{"state-volume-only", true, false},
		{"program-image-only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, cs := seedLiveWorker(t)
			c.manifest = manifest
			dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-live", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.addState {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name:         "agy-state",
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original-agy"}},
				})
				dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
					Name:      "agy-state",
					MountPath: "/var/lib/agy-state",
				})
			}
			if tc.addVolume {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name: "agy-program",
					VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
						Reference: "ghcr.io/lorelum/agent-platform/agy-assets:baseline-v1.0",
					}},
				})
			}
			if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.InspectWorker(ctx, "ctr-live"); !errors.Is(err, environment.ErrIncomplete) {
				t.Fatalf("InspectWorker(%s) err = %v, want ErrIncomplete", tc.name, err)
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }
