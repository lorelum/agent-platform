package k8s

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func ownedBy(refs []metav1.OwnerReference, kind string, uid types.UID) bool {
	for _, ref := range refs {
		if ref.Controller != nil && *ref.Controller && ref.Kind == kind && uid != "" && ref.UID == uid {
			return true
		}
	}
	return false
}

func residentLinkVersion(spec corev1.PodSpec) string {
	for _, container := range spec.Containers {
		if container.Name == "codex" {
			for _, env := range container.Env {
				if env.Name == "PASEO_LINK_VERSION" {
					return env.Value
				}
			}
		}
	}
	return ""
}

func residentImagesMatch(spec corev1.PodSpec, target *environment.ResidentCombination) bool {
	if target == nil || len(spec.Containers) != 1 || spec.Containers[0].Name != "codex" || spec.Containers[0].Image != target.Base.Repository+":"+target.Base.Tag {
		return false
	}
	if residentLinkVersion(spec) != target.PaseoLinkVersion {
		return false
	}
	imageVolume := ompAssetImageVolume(spec)
	assetCount := len(spec.InitContainers)
	if imageVolume != nil {
		image, ok := target.Agents["omp"]
		if !ok || imageVolume.Reference != image.Repository+":"+image.Tag ||
			!hasOMPAssetMount(spec.Containers[0].VolumeMounts) {
			return false
		}
		assetCount++
	}
	if assetCount != len(target.Agents) {
		return false
	}
	for _, init := range spec.InitContainers {
		agent := strings.TrimSuffix(init.Name, "-assets")
		image, ok := target.Agents[agent]
		if !ok || init.Name != agent+"-assets" || init.Image != image.Repository+":"+image.Tag ||
			(imageVolume != nil && init.Name == ompAssetContainer) {
			return false
		}
	}
	return true
}

func hasOMPAssetMount(mounts []corev1.VolumeMount) bool {
	for _, mount := range mounts {
		if mount.Name == ompProgramVolume && mount.MountPath == ompProgramPath {
			return mount.SubPath == ompImageSubPath && mount.ReadOnly
		}
	}
	return false
}

// The resident entrypoint verifies the retained server ID before exposing the
// execution listener. Require the corresponding binding in the Ready Pod spec.
func remotePaseoBindingMatches(spec corev1.PodSpec, id, serverID string) bool {
	if !paseo.ValidServerID(serverID) || len(spec.Containers) != 1 {
		return false
	}
	main := spec.Containers[0]
	probe := main.ReadinessProbe
	if probe == nil || probe.TCPSocket == nil || probe.TCPSocket.Port != intstr.FromInt(paseo.LinkPort) {
		return false
	}
	var worker, identity, uid, tlsPath bool
	for _, env := range main.Env {
		switch env.Name {
		case "PASEO_WORKER_ID":
			worker = env.Value == id
		case "PASEO_EXPECTED_SERVER_ID":
			identity = env.Value == serverID
		case "POD_UID":
			uid = env.ValueFrom != nil && env.ValueFrom.FieldRef != nil && env.ValueFrom.FieldRef.FieldPath == "metadata.uid"
		case "PASEO_LINK_TLS_DIR":
			tlsPath = env.Value == paseoLinkDir
		}
	}
	if !worker || !identity || !uid || !tlsPath {
		return false
	}
	for _, mount := range main.VolumeMounts {
		if mount.Name == paseoLinkVolume && mount.MountPath == paseoLinkDir && mount.ReadOnly && mount.SubPath == "" {
			for _, volume := range spec.Volumes {
				if volume.Name == mount.Name && volume.Secret != nil && volume.Secret.SecretName == paseoLinkSecretName(id) {
					return true
				}
			}
		}
	}
	return false
}

func (c *Client) ObserveResident(ctx context.Context, id string, refs environment.ObjectRefs, target *environment.ResidentCombination, serverID string) (environment.ResidentObservation, error) {
	result := environment.ResidentObservation{Pods: []environment.ResidentPod{}}
	if err := c.checkRef(refs); err != nil {
		return result, err
	}
	dep, err := c.getDeployment(ctx, refs)
	if err != nil {
		return result, err
	}
	labels := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: dep.Name}
	if err := verifyOwnership("deployment", dep.Name, dep.Labels, labels); err != nil {
		return result, err
	}
	matchesTarget := func(spec corev1.PodSpec) bool {
		return residentImagesMatch(spec, target) && (target.PaseoLinkVersion != paseo.RemoteLinkVersion || remotePaseoBindingMatches(spec, id, serverID))
	}
	result.TemplateMatches = matchesTarget(dep.Spec.Template.Spec) && dep.Status.ObservedGeneration >= dep.Generation
	if serverID != "" && result.TemplateMatches {
		svc, err := c.clientset.CoreV1().Services(c.namespace).Get(ctx, refs.Service, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return result, fmt.Errorf("read Paseo Service: %w", err)
		}
		result.TemplateMatches = false
		if err == nil {
			if err := verifyOwnership("service", svc.Name, svc.Labels, labels); err != nil {
				return result, err
			}
			port := int32(6767)
			if target.PaseoLinkVersion == paseo.RemoteLinkVersion {
				port = paseo.LinkPort
			}
			if maps.Equal(svc.Spec.Selector, map[string]string{LabelWorker: dep.Name}) {
				for _, actual := range svc.Spec.Ports {
					if actual.Port == port && actual.TargetPort == intstr.FromInt32(port) &&
						(actual.Protocol == "" || actual.Protocol == corev1.ProtocolTCP) {
						result.TemplateMatches = true
						break
					}
				}
			}
		}
	}
	if dep.Spec.Replicas != nil {
		result.DesiredReplicas = *dep.Spec.Replicas
	} else {
		result.DesiredReplicas = 1
	}
	selector := LabelWorker + "=" + dep.Name
	sets, err := c.clientset.AppsV1().ReplicaSets(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return result, fmt.Errorf("read resident replicasets: %w", err)
	}
	ownedSets := make(map[types.UID]bool, len(sets.Items))
	for _, set := range sets.Items {
		if err := verifyOwnership("replicaset", set.Name, set.Labels, labels); err != nil {
			return result, err
		}
		if !ownedBy(set.OwnerReferences, "Deployment", dep.UID) {
			return result, fmt.Errorf("%w: resident replicaset owner differs", environment.ErrConflict)
		}
		ownedSets[set.UID] = true
	}
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return result, fmt.Errorf("read resident pods: %w", err)
	}
	for _, pod := range pods.Items {
		if err := verifyOwnership("pod", pod.Name, pod.Labels, labels); err != nil {
			return result, err
		}
		owned := false
		for uid := range ownedSets {
			if ownedBy(pod.OwnerReferences, "ReplicaSet", uid) {
				owned = true
				break
			}
		}
		if !owned {
			return result, fmt.Errorf("%w: resident pod owner differs", environment.ErrConflict)
		}
		matches := matchesTarget(pod.Spec) &&
			pod.Annotations[AnnotationRestartedAt] == dep.Spec.Template.Annotations[AnnotationRestartedAt]
		observed := environment.ResidentPod{UID: string(pod.UID), Name: pod.Name, IP: pod.Status.PodIP, Images: map[string]string{}, Target: matches, Ready: podIsReady(&pod), Terminating: pod.DeletionTimestamp != nil}
		for _, container := range pod.Spec.Containers {
			observed.Images[container.Name] = container.Image
		}
		for _, container := range pod.Spec.InitContainers {
			observed.Images[container.Name] = container.Image
		}
		if image := ompAssetImageVolume(pod.Spec); image != nil {
			observed.Images[ompAssetContainer] = image.Reference
		}
		observed.Initialized = observed.Target && len(pod.Status.InitContainerStatuses) == len(pod.Spec.InitContainers)
		for _, status := range pod.Status.InitContainerStatuses {
			if status.State.Terminated == nil || status.State.Terminated.ExitCode != 0 || status.ImageID == "" {
				observed.Initialized = false
			}
			if failure := residentContainerFailure(status); failure != "" {
				observed.Failure = failure
			}
		}
		mainRunning := false
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == "codex" && status.State.Running != nil && status.ImageID != "" {
				mainRunning = true
			}
			if failure := residentContainerFailure(status); failure != "" {
				observed.Failure = failure
			}
		}
		observed.Initialized = observed.Initialized && mainRunning
		if pod.Status.Phase == corev1.PodFailed {
			observed.Failure = "pod_failed"
		}
		result.Pods = append(result.Pods, observed)
	}
	for _, condition := range dep.Status.Conditions {
		if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadlineExceeded" {
			result.State, result.Reason = "failed", "progress_deadline_exceeded"
		}
	}
	return result, nil
}

func residentContainerFailure(status corev1.ContainerStatus) string {
	if status.State.Terminated != nil && status.State.Terminated.ExitCode != 0 {
		return "container_exit"
	}
	if status.State.Waiting != nil {
		switch status.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull":
			return "image_pull_failed"
		case "CrashLoopBackOff":
			return "crash_loop"
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
			return "container_start_failed"
		}
	}
	return ""
}
