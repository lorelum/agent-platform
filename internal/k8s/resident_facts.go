package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResidentFacts is evidence for a maintenance switch, never a supply spec.
// External evidence is an authenticated maintainer's attestation; it is required
// when no current running Pod can prove the old image (including released).
type ResidentFacts struct {
	Refs     ObjectRefs `json:"refs"`
	Image    string     `json:"image"`
	Evidence string     `json:"evidence"`
}

func (c *Client) CollectResidentFacts(ctx context.Context, id string, refs ObjectRefs, released bool, external *ResidentFacts) (ResidentFacts, error) {
	facts := ResidentFacts{Refs: refs}
	dep, err := c.getDeployment(ctx, refs)
	if err != nil && !errors.Is(err, ErrObjectNotFound) {
		return facts, err
	}
	if dep != nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: dep.Name}); err != nil {
			return facts, err
		}
		facts.Refs.VolumeClaims, err = residentVolumeClaims(dep.Spec.Template.Spec)
		if err != nil {
			return facts, err
		}
		services, err := c.clientset.CoreV1().Services(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + dep.Name})
		if err != nil {
			return facts, fmt.Errorf("list service evidence: %w", err)
		}
		if len(services.Items) != 1 {
			return facts, fmt.Errorf("%w: unique service evidence required", ErrIncomplete)
		}
		facts.Refs.Service = services.Items[0].Name
		facts.Refs.IdentitySecret = ""
		for _, v := range dep.Spec.Template.Spec.Volumes {
			if v.Name == paseoIdentityVolume && v.Secret != nil {
				facts.Refs.IdentitySecret = v.Secret.SecretName
			}
			if v.Name == "codex-config" && v.ConfigMap != nil {
				facts.Refs.ConfigMap = v.ConfigMap.Name
			}
			if name := projectedConfigMapName(v); name != "" {
				facts.Refs.ConfigMap = name
			}
		}
		if err := validatePaseoIdentityMount(dep, id); err != nil {
			return facts, err
		}
		pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + dep.Name})
		if err != nil {
			return facts, fmt.Errorf("list worker evidence: %w", err)
		}
		if !released && dep.Spec.Replicas != nil && *dep.Spec.Replicas > 0 {
			for _, pod := range pods.Items {
				if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
					continue
				}
				if err := verifyOwnership("pod", pod.Name, pod.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: dep.Name}); err != nil {
					return facts, err
				}
				if len(pod.Spec.Containers) != 1 {
					return facts, fmt.Errorf("%w: ambiguous running container evidence", ErrSpecDrift)
				}
				for _, status := range pod.Status.ContainerStatuses {
					if status.Name == pod.Spec.Containers[0].Name && status.State.Running != nil && status.ImageID != "" {
						image := pod.Spec.Containers[0].Image
						if facts.Image != "" && facts.Image != image {
							return facts, fmt.Errorf("%w: running Pods disagree on image", ErrSpecDrift)
						}
						facts.Image = image
						facts.Evidence = "pod:" + pod.Name + " uid:" + string(pod.UID) + " imageID:" + status.ImageID
					}
				}
			}
		}
	}
	if external != nil {
		if external.Image == "" || strings.TrimSpace(external.Evidence) == "" {
			return facts, fmt.Errorf("%w: external image and evidence required", ErrInvalidSpec)
		}
		if facts.Image != "" && facts.Image != external.Image {
			return facts, fmt.Errorf("%w: external image contradicts running Pod", ErrSpecDrift)
		}
		if dep == nil {
			facts.Refs = external.Refs
		}
		if facts.Image == "" {
			facts.Image = external.Image
			facts.Evidence = "external:" + external.Evidence
		}
	}
	if facts.Image == "" {
		return facts, fmt.Errorf("%w: running image evidence missing; released template is not historical evidence; provide verified external facts", ErrIncomplete)
	}
	if facts.Refs.Namespace == "" {
		facts.Refs.Namespace = c.namespace
	}
	if facts.Refs.ContainerID == "" {
		facts.Refs.ContainerID = id
	}
	agents := map[string]ImageSpec{}
	if _, ok := facts.Refs.VolumeClaims["codex-home"]; ok {
		agents["codex"] = ImageSpec{}
	}
	if _, ok := facts.Refs.VolumeClaims["omp-state"]; ok {
		agents["omp"] = ImageSpec{}
	}
	if len(agents) == 0 {
		return facts, fmt.Errorf("%w: no resident agent volume evidence", ErrIncomplete)
	}
	spec := WorkerSpec{ContainerID: id, Namespace: c.namespace, Framework: "codex", AgentImages: agents, ExistingRefs: &facts.Refs}
	if err := validateExistingRefs(spec, facts.Refs); err != nil {
		return facts, err
	}
	if len(refs.PVCs) > 0 && !samePVCs(refs.PVCs, claimNames(&facts.Refs)) {
		return facts, fmt.Errorf("%w: volume evidence differs from recorded inventory", ErrSpecDrift)
	}
	if err := c.readPaseoIdentity(ctx, spec); err != nil {
		return facts, err
	}
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: facts.Refs.Deployment}
	targets := []struct {
		kind, name string
		get        func() (metav1.Object, error)
	}{
		{"service", facts.Refs.Service, func() (metav1.Object, error) {
			return c.clientset.CoreV1().Services(c.namespace).Get(ctx, facts.Refs.Service, metav1.GetOptions{})
		}},
		{"configmap", facts.Refs.ConfigMap, func() (metav1.Object, error) {
			return c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, facts.Refs.ConfigMap, metav1.GetOptions{})
		}},
	}
	for _, name := range claimNames(&facts.Refs) {
		targets = append(targets, struct {
			kind, name string
			get        func() (metav1.Object, error)
		}{"pvc", name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		}})
	}
	for _, target := range targets {
		obj, err := target.get()
		if apierrors.IsNotFound(err) {
			return facts, fmt.Errorf("%w: %s %s", ErrObjectNotFound, target.kind, target.name)
		}
		if err != nil {
			return facts, fmt.Errorf("read %s evidence: %w", target.kind, err)
		}
		if err := verifyOwnership(target.kind, obj.GetName(), obj.GetLabels(), ownership); err != nil {
			return facts, err
		}
	}
	facts.Refs.PVCs = nil
	return facts, nil
}

func splitImage(image string) ImageSpec {
	colon := strings.LastIndex(image, ":")
	if colon <= strings.LastIndex(image, "/") {
		return ImageSpec{Repository: image}
	}
	return ImageSpec{Repository: image[:colon], Tag: image[colon+1:]}
}

// Roles come from actual mount paths, not PVC names or inventory ordering.
// workspace and paseo-home always exist; codex-home and omp-state are optional
// according to the selected agent set (codex-only Pods stay unchanged).
func residentVolumeClaims(pod corev1.PodSpec) (map[string]string, error) {
	if len(pod.Containers) != 1 {
		return nil, fmt.Errorf("%w: single resident container required", ErrSpecDrift)
	}
	claims := make(map[string]string)
	optional := map[string]bool{"/root/.codex": true, "/var/lib/omp-state": true, "/var/lib/worker-content": true}
	for path, role := range map[string]string{
		"/workspace":              "workspace",
		"/root/.codex":            "codex-home",
		"/root/.paseo":            "paseo-home",
		"/var/lib/omp-state":      "omp-state",
		"/var/lib/worker-content": "worker-content",
	} {
		for _, mount := range pod.Containers[0].VolumeMounts {
			if mount.MountPath != path {
				continue
			}
			if mount.SubPath != "" || mount.SubPathExpr != "" {
				return nil, fmt.Errorf("%w: retained %s uses unsupported subPath", ErrSpecDrift, role)
			}
			for _, volume := range pod.Volumes {
				if volume.Name == mount.Name && volume.PersistentVolumeClaim != nil {
					claims[role] = volume.PersistentVolumeClaim.ClaimName
				}
			}
		}
		if claims[role] == "" && !optional[path] {
			return nil, fmt.Errorf("%w: PVC mount evidence missing for %s", ErrIncomplete, role)
		}
	}
	return claims, nil
}
