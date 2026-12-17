package k8s

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcileRetainsLegacyBridgeUntilTemplateUpdate(t *testing.T) {
	for _, test := range []struct {
		name   string
		layout func(string) corev1.Volume
	}{
		{"tls-only", func(id string) corev1.Volume { return bridgeCredentials(id, false) }},
		{"optional-instance-source", legacyCustomBridgeCredentials},
		{"optional-shared-mcp-source", legacySharedMCPBridgeCredentials},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			c, cs := newFakeOperator(t)
			c.bridge = &bridgeTrust{}
			spec := bridgeProjectionTestSpec()
			spec.CustomEnabled = true
			models := []byte("providers: {}\n")
			spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
			modelsStore := bridgeMust(NewOMPSecrets(c))
			bridgeMust(modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models))
			refs := bridgeMust(c.Provision(ctx, spec))
			spec.ExistingRefs = &refs
			deployments := cs.AppsV1().Deployments(spec.Namespace)
			readDeployment := func() *appsv1.Deployment {
				return bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
			}
			dep := readDeployment()
			legacy := test.layout(spec.ContainerID)
			*volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume) = legacy
			bridgeMust(deployments.Update(ctx, dep, metav1.UpdateOptions{}))
			if result, err := c.Reconcile(ctx, spec); err != nil || result.Changed {
				t.Fatalf("unchanged target replaced the legacy template: %+v, %v", result, err)
			}
			if live := volumeByName(readDeployment().Spec.Template.Spec.Volumes, bridgeVolume); live == nil || !sameBridgeVolume(*live, legacy) {
				t.Fatalf("legacy bridge volume changed: %+v", live)
			}
			// A confirmed combination can change capability metadata without changing images.
			spec.WorkerSkillsVersion = "1"
			if _, err := c.Reconcile(ctx, spec); err != nil {
				t.Fatal(err)
			}
			dep = readDeployment()
			volume := volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume)
			if volume == nil || !optionalSharedProjection(volume.Projected) {
				t.Fatalf("updated template did not project optional shared Custom sources: %+v", volume)
			}
			spec.CustomEnabled = false
			if _, err := c.Reconcile(ctx, spec); err != nil {
				t.Fatal(err)
			}
			volume = volumeByName(readDeployment().Spec.Template.Spec.Volumes, bridgeVolume)
			if volume == nil || volume.Projected != nil || volume.Secret == nil || volume.Secret.SecretName != bridgeSecretName(spec.ContainerID) {
				t.Fatalf("disabled target still projects a Custom source: %+v", volume)
			}
		})
	}
}

func TestReconcileReplacesRequiredSharedProjection(t *testing.T) {
	ctx := t.Context()
	c, cs := newFakeOperator(t)
	c.bridge = &bridgeTrust{}
	spec := bridgeProjectionTestSpec()
	spec.CustomEnabled = true
	models := []byte("providers: {}\n")
	spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
	modelsStore := bridgeMust(NewOMPSecrets(c))
	bridgeMust(modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models))
	refs := bridgeMust(c.Provision(ctx, spec))
	spec.ExistingRefs = &refs
	deployments := cs.AppsV1().Deployments(spec.Namespace)
	dep := bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
	projection := volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume).Projected
	if !optionalSharedProjection(projection) {
		t.Fatal("new Worker depends on the shared MCP Secret or has optional TLS")
	}
	// Reconcile still converges a pre-upgrade required shared MCP mount so a
	// missing ap-custom-mcp Secret cannot block Pod startup.
	dep = bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
	required := legacySharedMCPBridgeCredentials(spec.ContainerID)
	required.Projected.Sources[1].Secret.Optional = nil
	*volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume) = required
	bridgeMust(deployments.Update(ctx, dep, metav1.UpdateOptions{}))
	if result, err := c.Reconcile(ctx, spec); err != nil || !result.Changed {
		t.Fatalf("required shared projection did not converge on reconcile: %+v, %v", result, err)
	}
	dep = bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{}))
	if !optionalSharedProjection(volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume).Projected) {
		t.Fatal("reconciled Worker did not converge to optional shared MCP + web-search projection")
	}
	// A disabled Worker must never retain a pre-upgrade optional shared MCP projection.
	*volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume) = legacySharedMCPBridgeCredentials(spec.ContainerID)
	bridgeMust(deployments.Update(ctx, dep, metav1.UpdateOptions{}))
	spec.CustomEnabled = false
	if result, err := c.Reconcile(ctx, spec); err != nil || !result.Changed {
		t.Fatalf("disabled Worker retained optional shared MCP projection: %+v, %v", result, err)
	}
	volume := volumeByName(bridgeMust(deployments.Get(ctx, refs.Deployment, metav1.GetOptions{})).Spec.Template.Spec.Volumes, bridgeVolume)
	if volume == nil || volume.Projected != nil || volume.Secret == nil || volume.Secret.SecretName != bridgeSecretName(spec.ContainerID) {
		t.Fatalf("disabled Worker did not converge to tls-only projection: %+v", volume)
	}
}

func optionalSharedProjection(projection *corev1.ProjectedVolumeSource) bool {
	if projection == nil || len(projection.Sources) != 3 {
		return false
	}
	tls, mcp, web := projection.Sources[0].Secret, projection.Sources[1].Secret, projection.Sources[2].Secret
	return tls != nil && (tls.Optional == nil || !*tls.Optional) &&
		mcp != nil && mcp.Name == "ap-custom-mcp" && mcp.Optional != nil && *mcp.Optional &&
		len(mcp.Items) == 1 && mcp.Items[0].Key == "source.json" && mcp.Items[0].Path == "custom-mcp/source.json" &&
		web != nil && web.Name == "ap-custom-web-search" && web.Optional != nil && *web.Optional &&
		len(web.Items) == 1 && web.Items[0].Key == "config.json" && web.Items[0].Path == "web-search/config.json"
}

func TestCurrentBridgePodHonorsCustomProjectionTarget(t *testing.T) {
	for _, test := range []struct {
		name   string
		layout func(string) corev1.Volume
	}{
		{"tls-only", func(id string) corev1.Volume { return bridgeCredentials(id, false) }},
		{"optional-instance-source", legacyCustomBridgeCredentials},
		{"optional-shared-mcp-source", legacySharedMCPBridgeCredentials},
		{"required-shared-mcp-source", func(id string) corev1.Volume {
			volume := legacySharedMCPBridgeCredentials(id)
			volume.Projected.Sources[1].Secret.Optional = nil
			return volume
		}},
		{"optional-shared-mcp-source", legacySharedMCPBridgeCredentials},
		{"optional-shared-sources", func(id string) corev1.Volume { return bridgeCredentials(id, true) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			c, cs := newFakeOperator(t)
			spec := bridgeProjectionTestSpec()
			bundle := bridgeMust(renderWorker(spec))
			dep := &bundle.Deployment
			*volumeByName(dep.Spec.Template.Spec.Volumes, bridgeVolume) = test.layout(spec.ContainerID)
			dep.UID = "bridge-deployment"
			bridgeMust(cs.AppsV1().Deployments(spec.Namespace).Create(ctx, dep, metav1.CreateOptions{}))
			rs := bridgeMust(cs.AppsV1().ReplicaSets(spec.Namespace).Create(ctx, &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "bridge-rs", UID: "bridge-rs", Labels: dep.Labels,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
				Spec: appsv1.ReplicaSetSpec{Template: *dep.Spec.Template.DeepCopy()},
			}, metav1.CreateOptions{}))
			pod := bridgeMust(cs.CoreV1().Pods(spec.Namespace).Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "bridge-pod", UID: "bridge-pod", Labels: dep.Labels,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
				Spec: *rs.Spec.Template.Spec.DeepCopy(),
			}, metav1.CreateOptions{}))
			for _, enabled := range []bool{false, true} {
				spec.CustomEnabled = enabled
				wantUID := string(pod.UID)
				if !enabled && (test.name == "required-shared-mcp-source" || test.name == "optional-shared-mcp-source" || test.name == "optional-shared-sources") {
					wantUID = ""
				}
				result, err := c.currentBridgePod(ctx, spec, bundle.refs(spec.Namespace))
				if err != nil || result.UID != wantUID {
					t.Fatalf("customEnabled=%v: selected Pod %q, want %q, err=%v", enabled, result.UID, wantUID, err)
				}
			}
		})
	}
}

func bridgeProjectionTestSpec() environment.WorkerSpec {
	spec := bothAgentSpec()
	spec.Bridge = &environment.BridgeWorker{
		WorkerURL:           "wss://paseo-central.agents.svc:6767/ws",
		WorkerHost:          "worker.example.test",
		WorkerTLSServerName: "paseo-workerops.example.test",
	}
	return spec
}
