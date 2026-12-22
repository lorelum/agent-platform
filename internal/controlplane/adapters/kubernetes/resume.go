package k8s

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	bundle, err := renderWorkerWith(c.agentManifest(), spec)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	if err := c.validateBridgeSupply(ctx, spec); err != nil {
		return environment.ObjectRefs{}, err
	}
	retained, err := c.validateRetained(ctx, spec, bundle, false)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	dep := retained.deployment
	if dep != nil {
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return environment.ObjectRefs{}, err
		}
	}
	if spec.Bridge != nil && (dep == nil || dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0) {
		if err := c.revokeBridgeWorker(ctx, refs); err != nil {
			return environment.ObjectRefs{}, err
		}
		if err := c.waitBridgeStopped(ctx, refs); err != nil {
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
	// Release deliberately revokes this owned, disposable credential only.
	if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
		return environment.ObjectRefs{}, err
	}
	if dep == nil {
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{}); err != nil {
			return environment.ObjectRefs{}, fmt.Errorf("restore retained deployment: %w", classifyProvisionError("deployment", err))
		}
	}
	if _, err := c.reconcile(ctx, spec, reconcileResume); err != nil {
		return environment.ObjectRefs{}, err
	}
	return refs, nil
}

// validateExistingRefs is the field-level authority for retained resume refs:
// it checks namespace/container identity, DNS names, every selected agent's data
// volume role, and IPC secret identity before k8s uses the persisted names. Resident's
// builders only select persisted values; cleanup safety is separate and comes
// from deleteTargets' ownership check.
func validateExistingRefs(spec environment.WorkerSpec, refs environment.ObjectRefs) error {
	return validateExistingRefsWith(residentagents.Default(), spec, refs)
}

func validateExistingRefsWith(manifest residentagents.Manifest, spec environment.WorkerSpec, refs environment.ObjectRefs) error {
	if refs.Namespace != spec.Namespace || (refs.ContainerID != "" && refs.ContainerID != spec.ContainerID) {
		return fmt.Errorf("%w: retained namespace/container identity mismatch", environment.ErrSpecDrift)
	}
	if err := environment.ValidateStorageLayoutVersion(refs.StorageLayoutVersion); err != nil {
		return err
	}
	if spec.StorageLayoutVersion != "" && spec.StorageLayoutVersion != refs.StorageLayoutVersion {
		return fmt.Errorf("%w: retained storage layout version mismatch (%q vs %q)", environment.ErrSpecDrift, spec.StorageLayoutVersion, refs.StorageLayoutVersion)
	}
	for kind, name := range map[string]string{"deployment": refs.Deployment, "service": refs.Service, "configmap": refs.ConfigMap} {
		if name == "" || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%w: invalid retained %s name", environment.ErrSpecDrift, kind)
		}
	}
	if len(refs.VolumeClaims) == 0 {
		return fmt.Errorf("%w: verified data volume roles required", environment.ErrSpecDrift)
	}
	required := []string{"workspace"}
	if refs.StorageLayoutVersion == environment.StorageLayoutV2 {
		if _, hasLegacy := refs.VolumeClaims["paseo-home"]; hasLegacy {
			return fmt.Errorf("%w: storage layout v2 must not carry paseo-home PVC role", environment.ErrSpecDrift)
		}
	} else {
		required = append(required, "paseo-home")
	}
	for _, agent := range manifest.Agents() {
		if _, ok := spec.AgentImages[agent.ID]; ok && agent.StateVolume != nil {
			required = append(required, agent.StateVolume.Role)
		}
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

// VerifyResidentResources checks original claims and identity without performing
// Resume's credential recovery, scaling or first supply of pending content.
func (c *Client) VerifyResidentResources(ctx context.Context, spec environment.WorkerSpec) error {
	refs := *spec.ExistingRefs
	manifest := c.agentManifest()
	if err := validateExistingRefsWith(manifest, spec, refs); err != nil {
		return err
	}
	labels := bridgeWorkerLabels(refs)
	dep, err := c.getDeployment(ctx, refs)
	var mounted map[string]string
	if err == nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, labels); err != nil {
			return err
		}
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return err
		}
		mounted, err = validateLiveDeploymentStorageLayout(manifest, dep, refs.StorageLayoutVersion, true)
		if err != nil {
			return err
		}
		for role, claim := range mounted {
			if refs.VolumeClaims[role] != claim {
				return fmt.Errorf("%w: retained %s mount changed", environment.ErrSpecDrift, role)
			}
		}
	} else if !errors.Is(err, environment.ErrObjectNotFound) {
		return err
	}
	for role, name := range refs.VolumeClaims {
		pending := role == "worker-content" && spec.WorkerContentPending && dep != nil && mounted[role] == ""
		if dep != nil && mounted[role] == "" && !pending {
			return fmt.Errorf("%w: missing %s mount", environment.ErrSpecDrift, role)
		}
		pvc, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if pending && apierrors.IsNotFound(err) {
			continue
		}
		if err := verifyRetainedObject("pvc", name, pvc, err, labels); err != nil {
			return err
		}
		if pvc.DeletionTimestamp != nil {
			return fmt.Errorf("%w: %s PVC is terminating", environment.ErrSpecDrift, role)
		}
	}
	return c.readPaseoIdentity(ctx, spec)
}

func samePVCs(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

type retainedResources struct {
	deployment *appsv1.Deployment
	service    *corev1.Service
	configMap  *corev1.ConfigMap
	missingPVC bool
}

// validateRetained checks the retained resources before any writes in this phase.
// Resume calls it both before and after token recovery.
func (c *Client) validateRetained(ctx context.Context, spec environment.WorkerSpec, bundle *renderedBundle, requireAllPVCs bool) (retainedResources, error) {
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID, LabelWorker: bundle.Deployment.Name}
	dep, err := c.getDeployment(ctx, bundle.refs(spec.Namespace))
	if err != nil && !errors.Is(err, environment.ErrObjectNotFound) {
		return retainedResources{}, err
	}
	var mountedRoles map[string]string
	manifest := c.agentManifest()
	if dep != nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, ownership); err != nil {
			return retainedResources{}, err
		}
		if !selectorMatches(dep.Spec.Selector, bundle.Deployment.Spec.Selector) || !selectorTemplateMatches(dep.Spec.Selector, dep.Spec.Template.Labels) {
			return retainedResources{}, fmt.Errorf("%w: retained deployment selector drift", environment.ErrSpecDrift)
		}
		if err := validatePaseoPasswordRef(dep, spec.ContainerID); err != nil {
			return retainedResources{}, err
		}
		if err := validateRetainedDeploymentWith(manifest, spec, bundle, dep); err != nil {
			return retainedResources{}, err
		}
		if !requireAllPVCs {
			mountedRoles, err = residentVolumeClaimsWith(manifest, dep.Spec.Template.Spec)
			if err != nil {
				return retainedResources{}, fmt.Errorf("%w: retained volume topology: %v", environment.ErrSpecDrift, err)
			}
		}
	}
	svc, err := c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
	if err := verifyRetainedObject("service", bundle.Service.Name, svc, err, ownership); err != nil {
		return retainedResources{}, err
	}
	cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bundle.ConfigMap.Name, metav1.GetOptions{})
	if err := verifyRetainedObject("configmap", bundle.ConfigMap.Name, cm, err, ownership); err != nil {
		return retainedResources{}, err
	}
	retained := retainedResources{deployment: dep, service: svc, configMap: cm}
	defs := selectedPVCsWith(manifest, spec)
	for i, p := range bundle.PVCs {
		pvc, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, p.Name, metav1.GetOptions{})
		role := defs[i].role
		_, mounted := mountedRoles[role]
		// An explicit whole-group update can supply a newly selected role.
		required := requireAllPVCs || mounted || dep == nil || (role == "worker-content" && !spec.WorkerContentPending)
		if !required && apierrors.IsNotFound(err) {
			retained.missingPVC = true
			continue
		}
		if err := verifyRetainedObject("pvc", p.Name, pvc, err, ownership); err != nil {
			return retainedResources{}, err
		}
	}
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, environment.IPCSecretName(spec.ContainerID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return retained, nil
	}
	if err != nil {
		return retainedResources{}, fmt.Errorf("get retained IPC secret: %w", err)
	}
	if _, err := tokenFromSecret(spec.ContainerID, sec); err != nil {
		return retainedResources{}, err
	}
	return retained, nil
}

func verifyRetainedObject(what, name string, obj metav1.Object, err error, ownership map[string]string) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %s %s", environment.ErrObjectNotFound, what, name)
	}
	if err != nil {
		return fmt.Errorf("get retained %s %s: %w", what, name, err)
	}
	return verifyOwnership(what, obj.GetName(), obj.GetLabels(), ownership)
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
func validateRetainedDeploymentWith(manifest residentagents.Manifest, spec environment.WorkerSpec, bundle *renderedBundle, dep *appsv1.Deployment) error {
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
	layoutVersion, err := effectiveStorageLayout(spec)
	if err != nil {
		return err
	}
	roles, err := validateLiveDeploymentStorageLayout(manifest, dep, layoutVersion, true)
	if err != nil {
		return fmt.Errorf("%w: retained volume topology: %v", environment.ErrSpecDrift, err)
	}
	if layoutVersion == environment.StorageLayoutV2 {
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return err
		}
	}
	known := claimNames(spec.ExistingRefs)
	for role, name := range spec.ExistingRefs.VolumeClaims {
		// A role absent from the live Pod is a pending explicit whole-group
		// target (for example OMP newly selected); Reconcile converges it.
		if live, mounted := roles[role]; mounted && live != name {
			return fmt.Errorf("%w: retained %s mount identity drift", environment.ErrSpecDrift, role)
		}
	}
	for role := range roles {
		if _, expected := spec.ExistingRefs.VolumeClaims[role]; !expected {
			return fmt.Errorf("%w: retained deployment mounts unexpected PVC role %s", environment.ErrSpecDrift, role)
		}
	}
	for _, v := range livePod.Volumes {
		if v.Name == bridgeVolume {
			// Validate ownership independently of the target layout so a retained
			// Deployment can converge to a different layout in Reconcile.
			if !matchesBridgeCredentials(v, spec.ContainerID, true) {
				return fmt.Errorf("%w: retained bridge Secret identity drift", environment.ErrSpecDrift)
			}
			continue
		}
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
		if want.Name == paseoIdentityVolume || want.Name == bridgeVolume || want.PersistentVolumeClaim != nil {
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
