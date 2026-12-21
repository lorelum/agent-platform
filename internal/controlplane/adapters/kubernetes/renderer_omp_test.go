package k8s

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func bothAgentSpec() environment.WorkerSpec {
	spec := testSpec()
	spec.AgentImages["omp"] = environment.ImageSpec{Repository: "ghcr.io/lorelum/agent-platform/omp-assets", Tag: "baseline-v2.15"}
	spec.OMP = &environment.OMPProjection{
		ConfigYAML:   "extendedContext: true\n",
		ConfigSHA256: strings.Repeat("a", 64),
		ModelsSHA256: strings.Repeat("b", 64),
	}
	return spec
}

func volumeByName(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

func mountByName(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}

func TestOMPTopologyAddsAssetConfigAndStateWithoutRenamingMainContainer(t *testing.T) {
	bundle, err := renderWorker(bothAgentSpec())
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.PVCs) != 4 || bundle.PVCs[3].Name != "ctr-golden-omp-state" || bundle.PVCs[3].Spec.Resources.Requests.Storage().String() != "5Gi" {
		t.Fatalf("PVCs=%+v", bundle.PVCs)
	}
	dep := bundle.Deployment
	if dep.Spec.Template.Spec.Containers[0].Name != "codex" {
		t.Fatalf("main container=%s", dep.Spec.Template.Spec.Containers[0].Name)
	}
	init := dep.Spec.Template.Spec.InitContainers
	if len(init) != 0 {
		t.Fatalf("init=%+v", init)
	}
	program := volumeByName(dep.Spec.Template.Spec.Volumes, "omp-program")
	if program == nil || program.Image == nil || program.Image.Reference != "ghcr.io/lorelum/agent-platform/omp-assets:baseline-v2.15" ||
		program.Image.PullPolicy != corev1.PullIfNotPresent || program.EmptyDir != nil {
		t.Fatalf("OMP program volume=%+v", program)
	}
	main := dep.Spec.Template.Spec.Containers[0]
	mount := mountByName(main.VolumeMounts, "omp-program")
	if mount == nil || mount.MountPath != "/opt/agents/omp" || mount.SubPath != "opt/agent-assets/omp" || !mount.ReadOnly {
		t.Fatalf("OMP program mount=%+v", mount)
	}
	if mountByName(main.VolumeMounts, "omp-config") == nil || mountByName(main.VolumeMounts, "omp-state") == nil {
		t.Fatalf("omp mounts=%+v", main.VolumeMounts)
	}
	projected := volumeByName(dep.Spec.Template.Spec.Volumes, "omp-config")
	if projected == nil || projected.Projected == nil || len(projected.Projected.Sources) != 2 {
		t.Fatalf("projected=%+v", projected)
	}
	if projected.Projected.Sources[0].ConfigMap == nil || projected.Projected.Sources[0].ConfigMap.Items[0].Key != CMKeyOMPConfigYML {
		t.Fatalf("config source=%+v", projected.Projected.Sources[0])
	}
	if projected.Projected.Sources[1].Secret == nil || projected.Projected.Sources[1].Secret.Name != OMPModelsSecretName("ctr-golden") || projected.Projected.Sources[1].Secret.Items[0].Key != "models.yml" {
		t.Fatalf("secret source=%+v", projected.Projected.Sources[1])
	}
	if bundle.ConfigMap.Data[CMKeyOMPConfigYML] != "extendedContext: true\n" {
		t.Fatalf("configmap=%v", bundle.ConfigMap.Data)
	}
}

func TestCodexOnlyMountsFixedProgramImage(t *testing.T) {
	spec := testSpec()
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatal(err)
	}
	pod := bundle.Deployment.Spec.Template.Spec
	v := volumeByName(pod.Volumes, "codex-program")
	m := mountByName(pod.Containers[0].VolumeMounts, "codex-program")
	if v == nil || v.EmptyDir != nil || v.Image == nil || v.Image.Reference != imageReference(spec.AgentImages["codex"]) ||
		v.Image.PullPolicy != corev1.PullIfNotPresent || m == nil || m.MountPath != "/opt/agents/codex" || m.SubPath != "opt/agent-assets/codex" || !m.ReadOnly {
		t.Fatalf("incorrect Codex delivery: %+v %+v", v, m)
	}
	if len(bundle.PVCs) != 3 || len(pod.InitContainers) != 0 {
		t.Fatalf("pvc=%d init=%d", len(bundle.PVCs), len(bundle.Deployment.Spec.Template.Spec.InitContainers))
	}
	for _, vol := range bundle.Deployment.Spec.Template.Spec.Volumes {
		if strings.HasPrefix(vol.Name, "omp") {
			t.Fatalf("codex-only gained %s", vol.Name)
		}
	}
}

func TestOMPSelectionRequiresProjectionAndCompleteRefs(t *testing.T) {
	spec := testSpec()
	spec.AgentImages["omp"] = environment.ImageSpec{Repository: "ghcr.io/lorelum/agent-platform/omp-assets", Tag: "baseline-v2.15"}
	if _, err := renderWorker(spec); !errors.Is(err, environment.ErrInvalidSpec) {
		t.Fatalf("missing projection admitted: %v", err)
	}
	spec = bothAgentSpec()
	refs := DefaultRefs("agents", spec.ContainerID)
	refs.VolumeClaims = map[string]string{"workspace": "ctr-golden-workspace", "codex-home": "ctr-golden-codex", "paseo-home": "ctr-golden-paseo"}
	spec.ExistingRefs = &refs
	if _, err := renderWorker(spec); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("retained refs without the new role admitted: %v", err)
	}
	refs.VolumeClaims["omp-state"] = "old-omp-claim"
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := volumeByName(bundle.Deployment.Spec.Template.Spec.Volumes, "omp-state").PersistentVolumeClaim.ClaimName; got != "old-omp-claim" {
		t.Fatalf("restored claim=%s", got)
	}
}
