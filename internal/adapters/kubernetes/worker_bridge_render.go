package k8s

import (
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	bridgePort       = 4601
	bridgeVolume     = "worker-bridge-tls"
	bridgeAssets     = "worker-bridge-assets"
	bridgeTLSDir     = "/etc/worker-bridge"
	bridgeAssetsDir  = "/opt/paseo-worker-assets"
	bridgeOMPAsset   = "paseo-background-work.mjs"
	bridgeCertKey    = "worker.pem"
	bridgePrivateKey = "worker.key"
	bridgeClientCA   = "client-ca.pem"
)

func bridgeSecretName(id string) string { return id + "-bridge-tls" }

func renderBridgePod(dep *appsv1.Deployment, spec environment.WorkerSpec) error {
	if _, omp := spec.AgentImages["omp"]; omp {
		if len(validation.IsDNS1123Subdomain(spec.Bridge.OMPAssetsConfigMap)) != 0 {
			return fmt.Errorf("OMP bridge requires a pinned asset ConfigMap: %w", environment.ErrInvalidSpec)
		}
	} else if spec.Bridge.OMPAssetsConfigMap != "" {
		return fmt.Errorf("OMP bridge assets supplied without OMP: %w", environment.ErrInvalidSpec)
	}
	pod := &dep.Spec.Template.Spec
	worker := &pod.Containers[0]
	worker.Args = []string{"--worker-bridge"}
	worker.Env = append(worker.Env,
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
	if name := spec.Bridge.OMPAssetsConfigMap; name != "" {
		mode := int32(0444)
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: bridgeAssets, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}, DefaultMode: &mode,
				Items: []corev1.KeyToPath{{Key: bridgeOMPAsset, Path: bridgeOMPAsset}}},
		}})
		worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: bridgeAssets, MountPath: bridgeAssetsDir, ReadOnly: true})
	}
	return nil
}

func bridgeFieldEnv(name, field string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: field}}}
}

func isBridgeDeployment(dep *appsv1.Deployment) bool {
	if len(dep.Spec.Template.Spec.Containers) != 1 {
		return false
	}
	repository, _, _ := strings.Cut(dep.Spec.Template.Spec.Containers[0].Image, "@")
	return (environment.ResidentImage{Repository: repository}).IsBridge()
}
