package k8s

import (
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/environment"
	corev1 "k8s.io/api/core/v1"
)

func TestCustomMCPProjectionPreservesTLSOnlyWorker(t *testing.T) {
	const id = "ctr-000000000492"
	legacy := []corev1.Volume{bridgeCredentials(id, false)}
	current := []corev1.Volume{bridgeCredentials(id, true)}
	if volumesDrift(legacy, current) {
		t.Fatal("optional MCP projection would replace a healthy legacy Pod")
	}
	if volumesDrift(current, legacy) {
		t.Fatal("removing the old optional projection would replace a healthy Pod")
	}
	mergeVolumesInto(&legacy, current) // an explicit template replacement
	projection := legacy[0].Projected
	if projection == nil || projection.DefaultMode == nil || *projection.DefaultMode != 0400 || len(projection.Sources) != 2 {
		t.Fatal("template replacement did not deliver private credentials")
	}
	tls, source := projection.Sources[0].Secret, projection.Sources[1].Secret
	if tls == nil || tls.Name != bridgeSecretName(id) || tls.Optional != nil && *tls.Optional || source == nil || source.Name != id+"-custom-mcp" ||
		source.Optional == nil || !*source.Optional || len(source.Items) != 1 || source.Items[0].Key != "source.json" || bridgeTLSDir+"/"+source.Items[0].Path != "/etc/worker-bridge/custom-mcp/source.json" {
		t.Fatal("MCP must be optional and scoped to this Worker; TLS must remain mandatory")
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
		if !bridgePodWiringMatches(&bundle.Deployment, spec.ContainerID, spec.Bridge) {
			t.Fatalf("bridge wiring did not recognize its own rendered Pod, customEnabled=%v", enabled)
		}
	}
}
