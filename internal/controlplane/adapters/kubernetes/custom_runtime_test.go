package k8s

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCustomMCPProjectionPreservesTLSOnlyWorker(t *testing.T) {
	const id = "ctr-000000000492"
	legacy := []corev1.Volume{bridgeCredentials(id, false)}
	current := []corev1.Volume{bridgeCredentials(id, true)}
	if volumeReferencesDrift(legacy, current, id) {
		t.Fatal("enabling the shared projection alone would replace a retained TLS-only Pod")
	}
	if !volumesDrift(current, legacy) {
		t.Fatal("a disabled Worker still has the shared MCP projection")
	}
	mergeVolumesInto(&legacy, current) // an explicit template replacement
	projection := legacy[0].Projected
	if projection == nil || projection.DefaultMode == nil || *projection.DefaultMode != 0400 || len(projection.Sources) != 3 {
		t.Fatal("template replacement did not deliver private credentials")
	}
	tls, source, webSearch := projection.Sources[0].Secret, projection.Sources[1].Secret, projection.Sources[2].Secret
	if tls == nil || tls.Name != bridgeSecretName(id) || tls.Optional != nil && *tls.Optional || source == nil || source.Name != customMCPSecret ||
		source.Optional == nil || !*source.Optional || len(source.Items) != 1 || source.Items[0].Key != "source.json" || bridgeTLSDir+"/"+source.Items[0].Path != "/etc/worker-bridge/custom-mcp/source.json" ||
		webSearch == nil || webSearch.Name != customWebSearchSecret || webSearch.Optional == nil || !*webSearch.Optional || len(webSearch.Items) != 1 || webSearch.Items[0].Key != "config.json" || bridgeTLSDir+"/"+webSearch.Items[0].Path != "/etc/worker-bridge/web-search/config.json" {
		t.Fatal("shared Custom sources must be optional without relaxing the Worker's TLS identity")
	}
	source.Name = "another-worker-custom-mcp"
	if !volumesDrift(legacy, current) {
		t.Fatal("accepted a different Worker's MCP source")
	}
}

func TestCustomOptInDeliversPrivateRuntimeAssets(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		spec := bothAgentSpec()
		spec.CustomEnabled = enabled
		spec.Bridge = &environment.BridgeWorker{
			WorkerURL:           "wss://paseo-central.agents.svc:6767/ws",
			WorkerHost:          "ctr-golden.example.test",
			WorkerTLSServerName: "paseo-workerops.example.test",
		}
		bundle, err := renderWorker(spec)
		if err != nil {
			t.Fatal(err)
		}
		pod := bundle.Deployment.Spec.Template.Spec
		bridge := volumeByName(pod.Volumes, bridgeVolume)
		program := volumeByName(pod.Volumes, ompProgramVolume)
		if bridge == nil || (bridge.Projected != nil) != enabled || (bridge.Secret != nil) == enabled ||
			program == nil || (program.EmptyDir != nil) != enabled || (program.Image != nil) == enabled {
			t.Fatalf("unexpected bridge or OMP volumes for customEnabled=%v", enabled)
		}
		mount := mountByName(pod.Containers[0].VolumeMounts, ompProgramVolume)
		if mount == nil || !mount.ReadOnly || (mount.SubPath == "") != enabled {
			t.Fatalf("OMP worker mount = %+v, customEnabled=%v", mount, enabled)
		}
		init := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == ompAssetContainer })
		if enabled {
			if init < 0 || !slices.Equal(pod.InitContainers[init].Args, []string{ompProgramPath, "--custom-enabled"}) {
				t.Fatal("opted-in OMP Worker did not request runtime recipe from its image")
			}
		} else if init >= 0 {
			t.Fatal("opted-out OMP Worker should mount only the normal program image path")
		}
		if !bridgePodWiringMatches(&bundle.Deployment, spec.ContainerID, spec.Bridge, enabled) {
			t.Fatalf("bridge wiring did not recognize its own rendered Pod, customEnabled=%v", enabled)
		}
	}
}

func TestCustomImageVolumeDualSubPathRendering(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		spec := bridgeProjectionTestSpec()
		spec.CustomEnabled = enabled
		spec.OMPCustomImageVolumeVersion = "1"
		bundle, err := renderWorker(spec)
		if err != nil {
			t.Fatal(err)
		}
		dep := bundle.Deployment
		if dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"] != "1" {
			t.Fatalf("missing capability annotation: %+v", dep.Spec.Template.Annotations)
		}
		pod := dep.Spec.Template.Spec
		program := volumeByName(pod.Volumes, ompProgramVolume)
		if program == nil || program.EmptyDir != nil || program.Image == nil ||
			program.Image.Reference != spec.AgentImages["omp"].Repository+":"+spec.AgentImages["omp"].Tag {
			t.Fatalf("expected single ImageVolumeSource for omp-program, got %+v", program)
		}
		if slices.ContainsFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == ompAssetContainer }) {
			t.Fatalf("unexpected %s initContainer for customEnabled=%v with OMPCustomImageVolumeVersion=1", ompAssetContainer, enabled)
		}
		var ompMounts []corev1.VolumeMount
		for _, m := range pod.Containers[0].VolumeMounts {
			if m.Name == ompProgramVolume {
				ompMounts = append(ompMounts, m)
			}
		}
		wantMounts := []corev1.VolumeMount{
			{Name: ompProgramVolume, MountPath: ompProgramPath, SubPath: ompImageSubPath, ReadOnly: true},
		}
		if enabled {
			wantMounts = append(wantMounts, corev1.VolumeMount{
				Name: ompProgramVolume, MountPath: ompCustomRunnerPath, SubPath: ompCustomRunnerSubPath, ReadOnly: true,
			})
		}
		if !reflect.DeepEqual(ompMounts, wantMounts) {
			t.Fatalf("customEnabled=%v omp mounts = %+v, want %+v", enabled, ompMounts, wantMounts)
		}
		if !bridgePodWiringMatches(&dep, spec.ContainerID, spec.Bridge, enabled) {
			t.Fatalf("bridge wiring did not recognize dual-mount Pod, customEnabled=%v", enabled)
		}
		combination := environment.ResidentCombination{
			Base: environment.ResidentImage(spec.Image),
			Agents: map[string]environment.ResidentImage{
				"codex": environment.ResidentImage(spec.AgentImages["codex"]),
				"omp":   environment.ResidentImage(spec.AgentImages["omp"]),
			},
			OMPCustomImageVolumeVersion: "1",
		}
		if !residentImagesMatch(pod, &combination) {
			t.Fatalf("residentImagesMatch rejected dual-mount Pod, customEnabled=%v", enabled)
		}
	}
}

func TestReconcileRetainsCustomOMPCopyWithoutReplacingOrDowngrading(t *testing.T) {
	ctx := t.Context()
	c, cs := newFakeOperator(t)
	c.bridge = &bridgeTrust{}
	spec := bridgeProjectionTestSpec()
	spec.CustomEnabled = true
	models := []byte("providers: {}\n")
	spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
	modelsStore := bridgeMust(NewOMPSecrets(c))
	bridgeMust(modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models))

	// Provision an older CustomEnabled Worker (no OMPCustomImageVolumeVersion -> omp-assets --custom-enabled copy).
	refs := bridgeMust(c.Provision(ctx, spec))
	spec.ExistingRefs = &refs
	deployments := cs.AppsV1().Deployments(spec.Namespace)

	// Reconciling with OMPCustomImageVolumeVersion="1" and the SAME OMP image must preserve
	// the --custom-enabled copy layout and NOT replace the Pod.
	spec.OMPCustomImageVolumeVersion = "1"
	cs.ClearActions()
	if result, err := c.Reconcile(ctx, spec); err != nil || result.Changed {
		t.Fatalf("retained CustomEnabled copy Deployment was replaced: %+v, %v", result, err)
	}
	assertNoRetainedWrites(t, cs)
	dep := bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
	pod := dep.Spec.Template.Spec
	initIdx := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == ompAssetContainer })
	if initIdx < 0 || !slices.Equal(pod.InitContainers[initIdx].Args, []string{ompProgramPath, "--custom-enabled"}) {
		t.Fatalf("retained copy initContainer lost --custom-enabled: %+v", pod.InitContainers)
	}
	if program := volumeByName(pod.Volumes, ompProgramVolume); program == nil || program.EmptyDir == nil || program.Image != nil {
		t.Fatalf("retained copy volume changed: %+v", program)
	}

	// Updating the OMP image tag switches cleanly to dual read-only ImageVolume subPath mounts.
	nextOMP := spec.AgentImages["omp"]
	nextOMP.Tag = "baseline-v2.16"
	spec.AgentImages["omp"] = nextOMP
	if result, err := c.Reconcile(ctx, spec); err != nil || !result.Changed {
		t.Fatalf("image tag change did not upgrade to dual ImageVolume: %+v, %v", result, err)
	}
	dep = bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
	pod = dep.Spec.Template.Spec
	if slices.ContainsFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == ompAssetContainer }) {
		t.Fatalf("upgraded Deployment still has %s initContainer: %+v", ompAssetContainer, pod.InitContainers)
	}
	if program := volumeByName(pod.Volumes, ompProgramVolume); program == nil || program.Image == nil || program.Image.Reference != nextOMP.Repository+":"+nextOMP.Tag {
		t.Fatalf("upgraded Deployment did not switch to ImageVolume: %+v", program)
	}
	if !slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == ompProgramVolume && m.MountPath == ompCustomRunnerPath && m.SubPath == ompCustomRunnerSubPath && m.ReadOnly
	}) {
		t.Fatalf("upgraded Deployment missing custom runner subPath mount: %+v", pod.Containers[0].VolumeMounts)
	}
	if dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"] != "1" {
		t.Fatalf("upgraded Deployment missing capability annotation: %+v", dep.Spec.Template.Annotations)
	}
	cs.ClearActions()
	if result, err := c.Reconcile(ctx, spec); err != nil || result.Changed {
		t.Fatalf("steady-state dual ImageVolume Deployment drifted: %+v, %v", result, err)
	}
	assertNoRetainedWrites(t, cs)
}
