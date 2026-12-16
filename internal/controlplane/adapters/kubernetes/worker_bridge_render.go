package k8s

import (
	"fmt"
	"net/url"
	"slices"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

const (
	bridgePort            = 4601
	terminalPort          = 4602
	bridgeVolume          = "worker-bridge-tls"
	bridgeTLSDir          = "/etc/worker-bridge"
	bridgeCertKey         = "worker.pem"
	bridgePrivateKey      = "worker.key"
	bridgeClientCA        = "client-ca.pem"
	customMCPSecret       = "ap-custom-mcp"
	customWebSearchSecret = "ap-custom-web-search"
)

func bridgeSecretName(id string) string { return id + "-bridge-tls" }

func bridgeCredentials(id string, customEnabled bool) corev1.Volume {
	mode := int32(0400)
	name := bridgeSecretName(id)
	items := []corev1.KeyToPath{{Key: bridgeCertKey, Path: bridgeCertKey}, {Key: bridgePrivateKey, Path: bridgePrivateKey}, {Key: bridgeClientCA, Path: bridgeClientCA}}
	volume := corev1.Volume{Name: bridgeVolume}
	if !customEnabled {
		volume.Secret = &corev1.SecretVolumeSource{SecretName: name, DefaultMode: &mode, Items: items}
		return volume
	}
	volume.Projected = &corev1.ProjectedVolumeSource{DefaultMode: &mode, Sources: []corev1.VolumeProjection{
		{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Items: items}},
		{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: customMCPSecret}, Optional: ptr.To(true),
			Items: []corev1.KeyToPath{{Key: "source.json", Path: "custom-mcp/source.json"}}}},
		{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: customWebSearchSecret}, Optional: ptr.To(true),
			Items: []corev1.KeyToPath{{Key: "config.json", Path: "web-search/config.json"}}}},
	}}
	return volume
}

// Pre-web-search shared Custom projection (TLS + optional shared MCP).
func legacySharedMCPBridgeCredentials(id string) corev1.Volume {
	v := bridgeCredentials(id, true)
	v.Projected.Sources = v.Projected.Sources[:2]
	return v
}

// Older Deployments projected an optional, Worker-specific source.
func legacyCustomBridgeCredentials(id string) corev1.Volume {
	v := legacySharedMCPBridgeCredentials(id)
	source := v.Projected.Sources[1].Secret
	source.Name = id + "-custom-mcp"
	return v
}

// Run-role target resolution is independent of Central's wiring check. If a
// Pod projects a Custom source, verify its identity and private mount there too.
func customProjectionMatches(spec corev1.PodSpec, id string) bool {
	for _, v := range spec.Volumes {
		if v.Name != bridgeVolume || v.Projected == nil {
			continue
		}
		if !matchesBridgeCredentials(v, id, true) || len(spec.Containers) != 1 {
			return false
		}
		private := false
		for _, mount := range spec.Containers[0].VolumeMounts {
			if mount.Name == v.Name {
				if mount.MountPath != bridgeTLSDir || !mount.ReadOnly || mount.SubPath != "" || mount.SubPathExpr != "" {
					return false
				}
				private = true
			}
		}
		return private
	}
	return true // a legacy Pod need not have the optional source
}

func renderBridgePod(dep *appsv1.Deployment, spec environment.WorkerSpec) error {
	endpoint, err := url.Parse(spec.Bridge.WorkerURL)
	if err != nil || endpoint.Scheme != "wss" || endpoint.User != nil ||
		endpoint.EscapedPath() != "/ws" || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		len(validation.IsDNS1123Subdomain(endpoint.Hostname())) != 0 ||
		len(validation.IsDNS1123Subdomain(spec.Bridge.WorkerHost)) != 0 ||
		len(validation.IsDNS1123Subdomain(spec.Bridge.WorkerTLSServerName)) != 0 {
		return fmt.Errorf("invalid Central WorkerOps endpoint: %w", environment.ErrInvalidSpec)
	}
	pod := &dep.Spec.Template.Spec
	worker := &pod.Containers[0]
	worker.Env = append(worker.Env,
		corev1.EnvVar{Name: "PASEO_WORKER_URL", Value: spec.Bridge.WorkerURL},
		corev1.EnvVar{Name: "PASEO_WORKER_HOST", Value: spec.Bridge.WorkerHost},
		corev1.EnvVar{Name: "PASEO_WORKER_TLS_SERVER_NAME", Value: spec.Bridge.WorkerTLSServerName},
		bridgeFieldEnv("WORKER_BRIDGE_POD_UID", "metadata.uid"),
		bridgeFieldEnv("AP_BRIDGE_POD_IP", "status.podIP"),
		corev1.EnvVar{Name: "WORKER_BRIDGE_LISTEN", Value: "$(AP_BRIDGE_POD_IP):4601"},
		corev1.EnvVar{Name: "WORKER_BRIDGE_TLS_CERT", Value: bridgeTLSDir + "/" + bridgeCertKey},
		corev1.EnvVar{Name: "WORKER_BRIDGE_TLS_KEY", Value: bridgeTLSDir + "/" + bridgePrivateKey},
		corev1.EnvVar{Name: "WORKER_BRIDGE_CLIENT_CA", Value: bridgeTLSDir + "/" + bridgeClientCA},
	)
	worker.Ports[0] = corev1.ContainerPort{ContainerPort: bridgePort}
	worker.ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(bridgePort)}},
		PeriodSeconds: 2,
	}
	// kubelet requires every selected key before the Worker can start.
	pod.Volumes = append(pod.Volumes, bridgeCredentials(spec.ContainerID, spec.CustomEnabled))
	worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: bridgeVolume, MountPath: bridgeTLSDir, ReadOnly: true})
	return nil
}

func bridgeFieldEnv(name, field string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: field}}}
}

func isBridgeDeployment(dep *appsv1.Deployment) bool {
	return slices.ContainsFunc(dep.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == bridgeVolume
	})
}
