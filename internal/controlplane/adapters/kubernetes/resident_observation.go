package k8s

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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

func residentImagesMatch(spec corev1.PodSpec, target *environment.ResidentCombination) bool {
	return residentImagesMatchWith(residentagents.Default(), spec, target)
}

func residentImagesMatchWith(manifest residentagents.Manifest, spec corev1.PodSpec, target *environment.ResidentCombination) bool {
	if target == nil || len(spec.Containers) != 1 || spec.Containers[0].Name != "codex" || spec.Containers[0].Image != target.Base.Reference() {
		return false
	}
	matched := make(map[string]struct{}, len(target.Agents))
	for _, volume := range spec.Volumes {
		if volume.Image == nil {
			continue
		}
		agent, ok := manifest.LookupByProgramVolume(volume.Name)
		if !ok {
			continue
		}
		if agent.Delivery.Mode != residentagents.DeliveryImageVolume {
			return false
		}
		image, selected := target.Agents[agent.ID]
		if !selected || volume.Image.Reference != image.Reference() || !hasAgentImageMount(spec.Containers[0].VolumeMounts, agent) {
			return false
		}
		if _, dup := matched[agent.ID]; dup {
			return false
		}
		matched[agent.ID] = struct{}{}
	}
	for _, init := range spec.InitContainers {
		agent, ok := manifest.LookupByInitContainer(init.Name)
		if !ok {
			return false
		}
		image, selected := target.Agents[agent.ID]
		if !selected || init.Image != image.Reference() || agent.ID == "codex" && !validProgramCopy(spec, agent.Delivery, init) {
			return false
		}
		if _, dup := matched[agent.ID]; dup {
			return false
		}
		matched[agent.ID] = struct{}{}
	}
	return len(matched) == len(target.Agents)
}

// The legacy Codex exporter writes the entire volume. Ordinary legacy OMP
// instead mounts its copy writable, so it does not use this predicate.
func validProgramCopy(spec corev1.PodSpec, d residentagents.Delivery, init corev1.Container) bool {
	if !hasWholeProgramMount(init.VolumeMounts, d, false) || !hasWholeProgramMount(spec.Containers[0].VolumeMounts, d, true) {
		return false
	}
	found := false
	for _, v := range spec.Volumes {
		if v.Name == d.VolumeName {
			if found || v.EmptyDir == nil || v.Image != nil {
				return false
			}
			found = true
		}
	}
	return found
}

func hasWholeProgramMount(mounts []corev1.VolumeMount, d residentagents.Delivery, readOnly bool) bool {
	for _, m := range mounts {
		if m.MountPath == d.MountPath {
			return m.Name == d.VolumeName && m.ReadOnly == readOnly && m.SubPath == "" && m.SubPathExpr == ""
		}
	}
	return false
}

func hasAgentImageMount(mounts []corev1.VolumeMount, agent residentagents.Agent) bool {
	for _, mount := range mounts {
		if mount.Name == agent.Delivery.VolumeName && mount.MountPath == agent.Delivery.MountPath {
			return mount.SubPath == agent.Delivery.ImageSubPath && mount.SubPathExpr == "" && mount.ReadOnly
		}
	}
	return false
}

func (c *Client) ObserveResident(ctx context.Context, id string, refs environment.ObjectRefs, target *environment.ResidentCombination, bridge *environment.BridgeWorker) (environment.ResidentObservation, error) {
	result, err := c.observeResident(ctx, id, refs, target, bridge, true)
	if err != nil || bridge == nil || !result.TemplateMatches || result.DesiredReplicas != 1 || len(result.Pods) != 1 {
		return result, err
	}
	pod := result.Pods[0]
	if !pod.Target || !pod.Initialized || !pod.Ready || pod.Terminating {
		return result, nil
	}
	dns, err := c.bridgeServiceDNS(ctx, refs)
	if err != nil {
		return result, err
	}
	published, err := c.bridgeTargetPublished(ctx, id, targetForPod(pod.UID, dns))
	if published {
		result.BridgeTargetUID = pod.UID
	}
	return result, err
}

func (c *Client) observeResident(ctx context.Context, id string, refs environment.ObjectRefs, target *environment.ResidentCombination, bridge *environment.BridgeWorker, allowShared bool) (environment.ResidentObservation, error) {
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
	manifest := c.agentManifest()
	result.TemplateMatches = residentImagesMatchWith(manifest, dep.Spec.Template.Spec, target) && dep.Status.ObservedGeneration >= dep.Generation
	if bridge != nil {
		result.TemplateMatches = result.TemplateMatches && dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType &&
			bridgePodWiringMatches(dep, id, bridge, allowShared)
	}
	if dep.Spec.Replicas != nil {
		result.DesiredReplicas = *dep.Spec.Replicas
	} else {
		result.DesiredReplicas = 1
	}
	selector := LabelWorker + "=" + dep.Name
	// A controller creates its ReplicaSet before its Pods. Read Pods first so a newly
	// created Pod cannot be checked against a ReplicaSet list from before its creation.
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return result, fmt.Errorf("read resident pods: %w", err)
	}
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
		current := true
		if bridge != nil {
			template := set.Spec.Template.DeepCopy()
			delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
			current = apiequality.Semantic.DeepEqual(*template, dep.Spec.Template)
		}
		ownedSets[set.UID] = current
	}
	for _, pod := range pods.Items {
		if err := verifyOwnership("pod", pod.Name, pod.Labels, labels); err != nil {
			return result, err
		}
		owned := false
		current := false
		for uid, matches := range ownedSets {
			if ownedBy(pod.OwnerReferences, "ReplicaSet", uid) {
				owned = true
				current = matches
				break
			}
		}
		if !owned {
			return result, fmt.Errorf("%w: resident pod owner differs", environment.ErrConflict)
		}
		observed := environment.ResidentPod{UID: string(pod.UID), Name: pod.Name, Images: map[string]string{}, Target: residentImagesMatchWith(manifest, pod.Spec, target), Ready: podIsReady(&pod), Terminating: pod.DeletionTimestamp != nil}
		observed.Target = observed.Target && customProjectionMatches(pod.Spec, id)
		if bridge != nil {
			observed.Target = observed.Target && current && !podSpecDrifts(pod.Spec, dep.Spec.Template.Spec)
		}
		for _, container := range pod.Spec.Containers {
			observed.Images[container.Name] = container.Image
		}
		for _, container := range pod.Spec.InitContainers {
			observed.Images[container.Name] = container.Image
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.Image == nil {
				continue
			}
			if agent, ok := manifest.LookupByProgramVolume(volume.Name); ok {
				key := agent.Delivery.InitContainerName
				if key == "" {
					key = agent.ImageName
				}
				observed.Images[key] = volume.Image.Reference
			}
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
