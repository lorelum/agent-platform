package k8s

import (
	"fmt"
	"net/url"
	"slices"

	"github.com/lorelum/agent-platform/internal/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	bridgePort       = 4601
	terminalPort     = 4602
	bridgeVolume     = "worker-bridge-tls"
	bridgeTLSDir     = "/etc/worker-bridge"
	bridgeCertKey    = "worker.pem"
	bridgePrivateKey = "worker.key"
	bridgeClientCA   = "client-ca.pem"
)

func bridgeSecretName(id string) string { return id + "-bridge-tls" }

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
	// Required whole-directory projection gives kubelet a startup gate. The
	// bridge also validates the independently supplied UID before it listens.
	mode := int32(0400)
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: bridgeVolume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: bridgeSecretName(spec.ContainerID), DefaultMode: &mode,
			Items: []corev1.KeyToPath{{Key: bridgeCertKey, Path: bridgeCertKey}, {Key: bridgePrivateKey, Path: bridgePrivateKey}, {Key: bridgeClientCA, Path: bridgeClientCA}}},
	}})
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
