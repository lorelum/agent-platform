package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Resume wakes retained resources. Unlike Provision, this path has no create
// capability for data-bearing objects, including when they disappear mid-call.
func (c *Client) Resume(ctx context.Context, spec WorkerSpec, refs ObjectRefs) (ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return ObjectRefs{}, fmt.Errorf("%w: resume namespace mismatch", ErrInvalidSpec)
	}
	ordered, err := c.resolveRetainedRefs(ctx, spec, refs)
	if err != nil {
		return ObjectRefs{}, err
	}
	spec.ExistingRefs = &ordered
	one := int32(1)
	spec.Replicas = &one
	bundle, err := renderWorker(spec)
	if err != nil {
		return ObjectRefs{}, err
	}
	dep, err := c.validateRetained(ctx, spec, bundle)
	if err != nil {
		return ObjectRefs{}, err
	}
	if dep != nil {
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return ObjectRefs{}, err
		}
	}
	if err := c.readPaseoIdentity(ctx, spec); err != nil {
		return ObjectRefs{}, err
	}
	// Release deliberately revokes this owned, disposable credential only.
	if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
		return ObjectRefs{}, err
	}
	if dep == nil {
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{}); err != nil {
			return ObjectRefs{}, fmt.Errorf("restore retained deployment: %w", classifyProvisionError("deployment", err))
		}
	}
	if _, err := c.Reconcile(ctx, spec); err != nil {
		return ObjectRefs{}, err
	}
	return ordered, nil
}

// validateExistingRefs is the field-level authority for retained resume refs:
// it checks namespace/container identity, DNS names, exactly three distinct
// PVCs, and IPC secret identity before k8s uses the persisted names. Resident's
// builders only select persisted values; cleanup safety is separate and comes
// from deleteTargets' ownership check.
func validateExistingRefs(spec WorkerSpec, refs ObjectRefs) error {
	if refs.Namespace != spec.Namespace || (refs.ContainerID != "" && refs.ContainerID != spec.ContainerID) {
		return fmt.Errorf("%w: retained namespace/container identity mismatch", ErrSpecDrift)
	}
	for kind, name := range map[string]string{"deployment": refs.Deployment, "service": refs.Service, "configmap": refs.ConfigMap} {
		if name == "" || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%w: invalid retained %s name", ErrSpecDrift, kind)
		}
	}
	if len(refs.VolumeClaims) == 0 {
		return fmt.Errorf("%w: verified data volume roles required", ErrSpecDrift)
	}
	for _, role := range []string{"workspace", "codex-home", "paseo-home"} {
		if refs.VolumeClaims[role] == "" {
			return fmt.Errorf("%w: retained volume role %s missing", ErrSpecDrift, role)
		}
	}
	if refs.IdentitySecret != PaseoIdentitySecretName(spec.ContainerID) {
		return fmt.Errorf("%w: verified Paseo identity reference required", ErrSpecDrift)
	}
	seen := map[string]bool{}
	for _, name := range refs.VolumeClaims {
		if name == "" || seen[name] || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%w: invalid/duplicate retained PVC name", ErrSpecDrift)
		}
		seen[name] = true
	}
	if refs.Secret != "" && refs.Secret != IPCSecretName(spec.ContainerID) {
		return fmt.Errorf("%w: retained IPC secret identity mismatch", ErrSpecDrift)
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
func (c *Client) validateRetained(ctx context.Context, spec WorkerSpec, bundle *renderedBundle) (*appsv1.Deployment, error) {
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID, LabelWorker: bundle.Deployment.Name}
	dep, err := c.getDeployment(ctx, bundle.refs(spec.Namespace))
	if err != nil && !errors.Is(err, ErrObjectNotFound) {
		return nil, err
	}
	if dep != nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, ownership); err != nil {
			return nil, err
		}
		if !selectorMatches(dep.Spec.Selector, bundle.Deployment.Spec.Selector) || !selectorTemplateMatches(dep.Spec.Selector, dep.Spec.Template.Labels) {
			return nil, fmt.Errorf("%w: retained deployment selector drift", ErrSpecDrift)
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
	for _, p := range bundle.PVCs {
		name := p.Name
		targets = append(targets, struct {
			what, name string
			get        func() (metav1.Object, error)
		}{"pvc", name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		}})
	}
	for _, target := range targets {
		obj, err := target.get()
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s %s", ErrObjectNotFound, target.what, target.name)
		}
		if err != nil {
			return nil, fmt.Errorf("get retained %s %s: %w", target.what, target.name, err)
		}
		if err := verifyOwnership(target.what, obj.GetName(), obj.GetLabels(), ownership); err != nil {
			return nil, err
		}
	}
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, IPCSecretName(spec.ContainerID), metav1.GetOptions{})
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
		return fmt.Errorf("%w: %s: %v", ErrObjectNotFound, what, err)
	}
	return classifyProvisionError(what, err)
}

// resolveRetainedRefs establishes volume roles from the live object; persisted
// PVC lists are identities, not an ordering contract.
func (c *Client) resolveRetainedRefs(ctx context.Context, spec WorkerSpec, refs ObjectRefs) (ObjectRefs, error) {
	if err := validateExistingRefs(spec, refs); err != nil {
		return ObjectRefs{}, err
	}
	return refs, nil
}

// Recheck topology against the exact Deployment that will be updated, not only
// a previous preflight snapshot (objects can change between reads).
func validateRetainedDeployment(spec WorkerSpec, bundle *renderedBundle, dep *appsv1.Deployment) error {
	wantPod := bundle.Deployment.Spec.Template.Spec
	livePod := dep.Spec.Template.Spec
	if len(livePod.Containers) != len(wantPod.Containers) {
		return fmt.Errorf("%w: retained container topology drift", ErrSpecDrift)
	}
	for i := range wantPod.Containers {
		if livePod.Containers[i].Name != wantPod.Containers[i].Name {
			return fmt.Errorf("%w: retained container identity drift", ErrSpecDrift)
		}
	}
	roles, err := residentVolumeClaims(livePod)
	if err != nil {
		return fmt.Errorf("%w: retained volume topology: %v", ErrSpecDrift, err)
	}
	for role, name := range spec.ExistingRefs.VolumeClaims {
		if roles[role] != name {
			return fmt.Errorf("%w: retained %s mount identity drift", ErrSpecDrift, role)
		}
	}
	var pvcNames []string
	for _, v := range livePod.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name != bundle.ConfigMap.Name {
			return fmt.Errorf("%w: retained deployment ConfigMap identity drift", ErrSpecDrift)
		}
		if v.PersistentVolumeClaim != nil {
			pvcNames = append(pvcNames, v.PersistentVolumeClaim.ClaimName)
		}
	}
	if !samePVCs(pvcNames, claimNames(spec.ExistingRefs)) {
		return fmt.Errorf("%w: retained deployment PVC identities drift", ErrSpecDrift)
	}
	for _, want := range wantPod.Volumes {
		// Identity is checked separately before Pod mutations; config-only updates
		// must remain available to unmigrated workers without changing their Pod.
		if want.Name == paseoIdentityVolume || want.PersistentVolumeClaim != nil {
			continue
		}
		if want.PersistentVolumeClaim == nil && want.ConfigMap == nil && want.Secret == nil {
			continue
		}
		found := false
		for _, live := range livePod.Volumes {
			if live.Name != want.Name {
				continue
			}
			switch {
			case want.PersistentVolumeClaim != nil:
				found = live.PersistentVolumeClaim != nil && live.PersistentVolumeClaim.ClaimName == want.PersistentVolumeClaim.ClaimName
			case want.ConfigMap != nil:
				found = live.ConfigMap != nil && live.ConfigMap.Name == want.ConfigMap.Name
			case want.Secret != nil:
				found = live.Secret != nil && live.Secret.SecretName == want.Secret.SecretName
			}
		}
		if !found {
			return fmt.Errorf("%w: retained volume %s identity drift", ErrSpecDrift, want.Name)
		}
	}
	return nil
}

// PVCs is an inventory for old records and orphan discovery. Once roles are
// verified, only those role references authorize data recovery and deletion.
func claimNames(refs *ObjectRefs) []string {
	if len(refs.VolumeClaims) == 0 {
		return refs.PVCs
	}
	names := make([]string, 0, len(refs.VolumeClaims))
	for _, name := range refs.VolumeClaims {
		names = append(names, name)
	}
	return names
}
