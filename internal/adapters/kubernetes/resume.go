package k8s

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/environment"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Resume wakes retained resources. Unlike Provision, this path has no create
// capability for data-bearing objects, including when they disappear mid-call.
func (c *Client) Resume(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return environment.ObjectRefs{}, fmt.Errorf("%w: resume namespace mismatch", environment.ErrInvalidSpec)
	}
	spec.ExistingRefs = &refs
	one := int32(1)
	spec.Replicas = &one
	bundle, err := renderWorker(spec)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	dep, err := c.validateRetained(ctx, spec, bundle)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	if dep != nil {
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return environment.ObjectRefs{}, err
		}
	}
	if _, err := c.ReadPaseoPassword(ctx, spec.ContainerID); err != nil {
		return environment.ObjectRefs{}, err
	}
	if err := c.readPaseoIdentity(ctx, spec); err != nil {
		return environment.ObjectRefs{}, err
	}
	if err := c.readOMPModels(ctx, spec); err != nil {
		return environment.ObjectRefs{}, err
	}
	if err := c.ensurePaseoLinkSecret(ctx, spec, bundle); err != nil {
		return environment.ObjectRefs{}, err
	}
	// Release deliberately revokes this owned, disposable credential only.
	if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
		return environment.ObjectRefs{}, err
	}
	if dep == nil {
		if err := c.confirmFormerWorkerPodsGone(ctx, spec.ContainerID, bundle.Deployment.Name); err != nil {
			return environment.ObjectRefs{}, err
		}
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{}); err != nil {
			return environment.ObjectRefs{}, fmt.Errorf("restore retained deployment: %w", classifyProvisionError("deployment", err))
		}
	}
	if _, err := c.Reconcile(ctx, spec); err != nil {
		return environment.ObjectRefs{}, err
	}
	return refs, nil
}

// ConfirmResidentStopped verifies release before the accepted state permits a new writer.
func (c *Client) ConfirmResidentStopped(ctx context.Context, refs environment.ObjectRefs) error {
	dep, err := c.getDeployment(ctx, refs)
	if err != nil && !errors.Is(err, environment.ErrObjectNotFound) {
		return err
	}
	if dep != nil {
		ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: refs.ContainerID, LabelWorker: refs.Deployment}
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, ownership); err != nil {
			return err
		}
		if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 || dep.Status.ObservedGeneration < dep.Generation {
			return environment.ErrFormerWorkerPodPending
		}
	}
	return c.confirmFormerWorkerPodsGone(ctx, refs.ContainerID, refs.Deployment)
}

// A missing Deployment does not prove its processes have exited. Wait until
// every former writer is gone, including Pods already marked for deletion.
func (c *Client) confirmFormerWorkerPodsGone(ctx context.Context, id, deployment string) error {
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + deployment})
	if err != nil {
		return fmt.Errorf("observe former worker Pods: %w", err)
	}
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: deployment}
	for _, pod := range pods.Items {
		if err := verifyOwnership("pod", pod.Name, pod.Labels, ownership); err != nil {
			return err
		}
	}
	if len(pods.Items) != 0 {
		return fmt.Errorf("restore deployment %s: %w", deployment, environment.ErrFormerWorkerPodPending)
	}
	return nil
}

// validateExistingRefs is the field-level authority for retained resume refs:
// it checks namespace/container identity, DNS names, every selected agent's data
// volume role, and IPC secret identity before k8s uses the persisted names. Resident's
// builders only select persisted values; cleanup safety is separate and comes
// from deleteTargets' ownership check.
func validateExistingRefs(spec environment.WorkerSpec, refs environment.ObjectRefs) error {
	if refs.Namespace != spec.Namespace || (refs.ContainerID != "" && refs.ContainerID != spec.ContainerID) {
		return fmt.Errorf("%w: retained namespace/container identity mismatch", environment.ErrSpecDrift)
	}
	for kind, name := range map[string]string{"deployment": refs.Deployment, "service": refs.Service, "configmap": refs.ConfigMap} {
		if name == "" || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%w: invalid retained %s name", environment.ErrSpecDrift, kind)
		}
	}
	if len(refs.VolumeClaims) == 0 {
		return fmt.Errorf("%w: verified data volume roles required", environment.ErrSpecDrift)
	}
	required := []string{"workspace", "paseo-home"}
	if _, ok := spec.AgentImages["codex"]; ok {
		required = append(required, "codex-home")
	}
	if _, ok := spec.AgentImages["omp"]; ok {
		required = append(required, "omp-state")
	}
	if spec.WorkerContent {
		required = append(required, "worker-content")
	}
	for _, role := range required {
		if refs.VolumeClaims[role] == "" {
			return fmt.Errorf("%w: retained volume role %s missing", environment.ErrSpecDrift, role)
		}
	}
	if refs.IdentitySecret != environment.PaseoIdentitySecretName(spec.ContainerID) {
		return fmt.Errorf("%w: verified Paseo identity reference required", environment.ErrSpecDrift)
	}
	seen := map[string]bool{}
	for _, name := range refs.VolumeClaims {
		if name == "" || seen[name] || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%w: invalid/duplicate retained PVC name", environment.ErrSpecDrift)
		}
		seen[name] = true
	}
	if refs.Secret != "" && refs.Secret != environment.IPCSecretName(spec.ContainerID) {
		return fmt.Errorf("%w: retained IPC secret identity mismatch", environment.ErrSpecDrift)
	}
	return nil
}

func samePVCs(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// validateRetained is a read-only preflight: every retained object and identity
// is checked before the first write. Reconcile repeats it after token recovery.
func (c *Client) validateRetained(ctx context.Context, spec environment.WorkerSpec, bundle *renderedBundle) (*appsv1.Deployment, error) {
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID, LabelWorker: bundle.Deployment.Name}
	dep, err := c.getDeployment(ctx, bundle.refs(spec.Namespace))
	if err != nil && !errors.Is(err, environment.ErrObjectNotFound) {
		return nil, err
	}
	if dep != nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, ownership); err != nil {
			return nil, err
		}
		if !selectorMatches(dep.Spec.Selector, bundle.Deployment.Spec.Selector) || !selectorTemplateMatches(dep.Spec.Selector, dep.Spec.Template.Labels) {
			return nil, fmt.Errorf("%w: retained deployment selector drift", environment.ErrSpecDrift)
		}
		if err := validatePaseoPasswordRef(dep, spec.ContainerID); err != nil {
			return nil, err
		}
		if err := validateRetainedDeployment(spec, bundle, dep); err != nil {
			return nil, err
		}
	}
	targets := []struct {
		what, name string
		get        func() (metav1.Object, error)
	}{
		{"service", bundle.Service.Name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
		}},
		{"configmap", bundle.ConfigMap.Name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bundle.ConfigMap.Name, metav1.GetOptions{})
		}},
	}
	mountedRoles := map[string]string{}
	if dep != nil {
		mountedRoles, err = residentVolumeClaims(dep.Spec.Template.Spec)
		if err != nil {
			return nil, fmt.Errorf("%w: retained volume topology: %v", environment.ErrSpecDrift, err)
		}
	}
	defs := selectedPVCs(spec)
	pvcTargets := make([]struct {
		what, name string
		required   bool
		get        func() (metav1.Object, error)
	}, 0, len(bundle.PVCs))
	for i, p := range bundle.PVCs {
		role := defs[i].role
		_, mounted := mountedRoles[role]
		// A newly selected role no live Pod mounts is supplied by the explicit
		// update; Reconcile creates it. Missing mounted data still fails.
		pvcTargets = append(pvcTargets, struct {
			what, name string
			required   bool
			get        func() (metav1.Object, error)
		}{"pvc", p.Name, mounted || dep == nil || (role == "worker-content" && !spec.WorkerContentPending), func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, p.Name, metav1.GetOptions{})
		}})
	}
	for _, target := range targets {
		obj, err := target.get()
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s %s", environment.ErrObjectNotFound, target.what, target.name)
		}
		if err != nil {
			return nil, fmt.Errorf("get retained %s %s: %w", target.what, target.name, err)
		}
		if err := verifyOwnership(target.what, obj.GetName(), obj.GetLabels(), ownership); err != nil {
			return nil, err
		}
	}
	for _, target := range pvcTargets {
		obj, err := target.get()
		if apierrors.IsNotFound(err) {
			if !target.required {
				continue
			}
			return nil, fmt.Errorf("%w: %s %s", environment.ErrObjectNotFound, target.what, target.name)
		}
		if err != nil {
			return nil, fmt.Errorf("get retained %s %s: %w", target.what, target.name, err)
		}
		if err := verifyOwnership(target.what, obj.GetName(), obj.GetLabels(), ownership); err != nil {
			return nil, err
		}
	}
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, environment.IPCSecretName(spec.ContainerID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return dep, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get retained IPC secret: %w", err)
	}
	_, err = tokenFromSecret(spec.ContainerID, sec)
	if err != nil {
		return nil, err
	}
	return dep, nil
}

// A disappearance on Update is just as terminal as a disappearance on Get.
func classifyRetainedError(what string, err error) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %s: %v", environment.ErrObjectNotFound, what, err)
	}
	return classifyProvisionError(what, err)
}

// Recheck topology against the exact Deployment that will be updated, not only
// a previous preflight snapshot (objects can change between reads).
func validateRetainedDeployment(spec environment.WorkerSpec, bundle *renderedBundle, dep *appsv1.Deployment) error {
	wantPod := bundle.Deployment.Spec.Template.Spec
	livePod := dep.Spec.Template.Spec
	if len(livePod.Containers) != len(wantPod.Containers) {
		return fmt.Errorf("%w: retained container topology drift", environment.ErrSpecDrift)
	}
	for i := range wantPod.Containers {
		if livePod.Containers[i].Name != wantPod.Containers[i].Name {
			return fmt.Errorf("%w: retained container identity drift", environment.ErrSpecDrift)
		}
	}
	roles, err := residentVolumeClaims(livePod)
	if err != nil {
		return fmt.Errorf("%w: retained volume topology: %v", environment.ErrSpecDrift, err)
	}
	known := claimNames(spec.ExistingRefs)
	for role, name := range spec.ExistingRefs.VolumeClaims {
		// A role absent from the live Pod is a pending explicit whole-group
		// target (for example OMP newly selected); Reconcile converges it.
		if live, mounted := roles[role]; mounted && live != name {
			return fmt.Errorf("%w: retained %s mount identity drift", environment.ErrSpecDrift, role)
		}
	}
	for _, v := range livePod.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name != bundle.ConfigMap.Name {
			return fmt.Errorf("%w: retained deployment ConfigMap identity drift", environment.ErrSpecDrift)
		}
		if v.Secret != nil && v.Name == ompConfigVolume && v.Secret.SecretName != OMPModelsSecretName(spec.ContainerID) {
			return fmt.Errorf("%w: retained deployment OMP models secret drift", environment.ErrSpecDrift)
		}
		if claim := v.PersistentVolumeClaim; claim != nil && !slices.Contains(known, claim.ClaimName) {
			return fmt.Errorf("%w: retained deployment has an unknown PVC %s", environment.ErrSpecDrift, claim.ClaimName)
		}
		if v.Projected != nil {
			if name := projectedConfigMapName(v); name != "" && name != bundle.ConfigMap.Name {
				return fmt.Errorf("%w: retained deployment projected ConfigMap identity drift", environment.ErrSpecDrift)
			}
			if name := projectedSecretName(v); name != "" && name != OMPModelsSecretName(spec.ContainerID) {
				return fmt.Errorf("%w: retained deployment projected Secret identity drift", environment.ErrSpecDrift)
			}
		}
	}
	for _, want := range wantPod.Volumes {
		// Identity is checked separately before Pod mutations; config-only updates
		// must remain available to unmigrated workers without changing their Pod.
		if want.Name == paseoIdentityVolume || want.PersistentVolumeClaim != nil {
			continue
		}
		// This shared credential reference is explicitly mutable through worker
		// maintenance, unlike retained data and Paseo identity references.
		if want.Name == "github-auth" && spec.GHVersion == "2.97.0" {
			continue
		}
		if want.ConfigMap == nil && want.Secret == nil && want.Projected == nil {
			continue
		}
		// Missing wanted volumes are a pending explicit target; the Pod template is
		// replaced by Reconcile. Existing volumes with the same name must match.
		for _, live := range livePod.Volumes {
			if live.Name != want.Name {
				continue
			}
			if !sameVolumeReference(live, want) {
				return fmt.Errorf("%w: retained volume %s identity drift", environment.ErrSpecDrift, want.Name)
			}
		}
	}
	return nil
}

// PVCs is an inventory for old records and orphan discovery. Once roles are
// verified, only those role references authorize data recovery and deletion.
func claimNames(refs *environment.ObjectRefs) []string {
	if len(refs.VolumeClaims) == 0 {
		return refs.PVCs
	}
	names := make([]string, 0, len(refs.VolumeClaims))
	for _, name := range refs.VolumeClaims {
		names = append(names, name)
	}
	return names
}
