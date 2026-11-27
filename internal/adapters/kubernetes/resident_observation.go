package k8s

import (
	"context"
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

func (c *Client) ObserveResident(ctx context.Context, id string, refs environment.ObjectRefs, target *environment.ResidentCombination) (environment.ResidentObservation, error) {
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
	result.TemplateMatches = residentImagesMatch(dep.Spec.Template.Spec, target) && dep.Status.ObservedGeneration >= dep.Generation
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
		observed := environment.ResidentPod{UID: string(pod.UID), Name: pod.Name, IP: pod.Status.PodIP, LinkVersion: residentLinkVersion(pod.Spec), Images: map[string]string{}, Target: residentImagesMatch(pod.Spec, target), Ready: podIsReady(&pod), Terminating: pod.DeletionTimestamp != nil}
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
