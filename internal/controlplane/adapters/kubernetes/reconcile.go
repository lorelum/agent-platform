package k8s

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	"reflect"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type reconcileMode uint8

const (
	reconcileWorker reconcileMode = iota
	reconcileConfigOnly
	reconcileResume
)

// Reconcile 对平台归属一致的 worker 做有限 drift 修复；不可变字段漂移直接报错。
// 不删除对象，不修改 Deployment selector、Service clusterIP 或 PVC 不可变字段。
func (c *Client) Reconcile(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	return c.reconcile(ctx, spec, reconcileWorker)
}

// ReconcileConfig changes only the owned ConfigMap, never the Pod template or Service.
func (c *Client) ReconcileConfig(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	return c.reconcile(ctx, spec, reconcileConfigOnly)
}

func (c *Client) reconcile(ctx context.Context, spec environment.WorkerSpec, mode reconcileMode) (environment.ReconcileResult, error) {
	configOnly := mode == reconcileConfigOnly
	if spec.Namespace != c.namespace {
		return environment.ReconcileResult{}, fmt.Errorf("%w: spec namespace %q 与 client 绑定的 %q 不符", environment.ErrInvalidSpec, spec.Namespace, c.namespace)
	}
	manifest := c.agentManifest()
	bundle, err := renderWorkerWith(manifest, spec)
	if err != nil {
		return environment.ReconcileResult{}, err
	}
	var retained retainedResources
	if spec.ExistingRefs != nil {
		retained, err = c.validateRetained(ctx, spec, bundle, configOnly)
		if err != nil {
			return environment.ReconcileResult{}, err
		}
	}
	refs := bundle.refs(spec.Namespace)
	bridgeTarget := spec.Bridge != nil
	released := bundle.Deployment.Spec.Replicas != nil && *bundle.Deployment.Spec.Replicas == 0
	if !configOnly && !released {
		if err := c.validateBridgeSupply(ctx, spec); err != nil {
			return environment.ReconcileResult{}, err
		}
	}
	result := environment.ReconcileResult{Refs: refs}
	if _, err := c.ReadPaseoPassword(ctx, spec.ContainerID); err != nil {
		return result, err
	}
	if err := c.readOMPModels(ctx, spec); err != nil {
		return result, err
	}
	// 这些标签用于归属和 selector 身份；漂移不能安全地自动修复。
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID, LabelWorker: bundle.Deployment.Name}

	if configOnly && retained.deployment != nil {
		if refs.StorageLayoutVersion == environment.StorageLayoutV2 {
			if err := c.readPaseoIdentity(ctx, spec); err != nil {
				return result, err
			}
		}
		return c.finishReconcile(ctx, bundle, retained.configMap, ownership, result, configOnly, spec.OMPModelsChanged)
	}

	// Reuse the validated Deployment (including resourceVersion) from
	// validateRetained while no writes have intervened in this pass.
	dep := retained.deployment
	reuseDeployment := (mode == reconcileResume || mode == reconcileWorker) && dep != nil
	if !reuseDeployment {
		dep, err = c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
	}
	if !configOnly && bridgeTarget && apierrors.IsNotFound(err) && spec.ExistingRefs != nil {
		if revokeErr := c.revokeBridgeWorker(ctx, refs); revokeErr != nil {
			return result, revokeErr
		}
	}
	if apierrors.IsNotFound(err) && spec.ExistingRefs != nil && !configOnly {
		if err := c.readPaseoIdentity(ctx, spec); err != nil {
			return result, err
		}
		if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
			return result, err
		}
		dep, err = c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{})
		result.Changed = err == nil
	}
	if apierrors.IsNotFound(err) {
		return result, fmt.Errorf("%w: deployment %s", environment.ErrObjectNotFound, bundle.Deployment.Name)
	}
	if err != nil {
		return result, fmt.Errorf("get deployment for reconcile: %w", err)
	}
	if !reuseDeployment {
		if err := validatePaseoPasswordRef(dep, spec.ContainerID); err != nil {
			return result, err
		}
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, ownership); err != nil {
			return result, err
		}
		if !selectorMatches(dep.Spec.Selector, bundle.Deployment.Spec.Selector) || !selectorTemplateMatches(dep.Spec.Selector, dep.Spec.Template.Labels) {
			return result, fmt.Errorf("%w: deployment selector or selector label drift", environment.ErrSpecDrift)
		}
	}
	oldBridge := isBridgeDeployment(dep)
	if spec.ExistingRefs != nil {
		if !reuseDeployment {
			if err := validateRetainedDeploymentWith(manifest, spec, bundle, dep); err != nil {
				return result, err
			}
		}
		// Keep non-platform scratch mounts while adding the selected program volume.
		wantPod := &bundle.Deployment.Spec.Template.Spec
		retainCodexAssetCopy(manifest, &dep.Spec.Template.Spec, wantPod)
		if retainOMPAssetCopy(&dep.Spec.Template.Spec, wantPod, spec.CustomEnabled) &&
			dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"] == "" {
			delete(bundle.Deployment.Spec.Template.Annotations, "agentplatform.io/omp-custom-image-volume-version")
		}
		for _, volume := range dep.Spec.Template.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil || volume.Name == "github-auth" || manifest.IsProgramVolume(volume.Name) {
				continue
			}
			// Platform-owned projected/config/secret references converge to the
			// target; unmanaged volumes (including non-agent image volumes) stay
			// paired with their mounts.
			if volume.ConfigMap != nil || volume.Secret != nil || volume.Projected != nil {
				continue
			}
			if !slices.ContainsFunc(wantPod.Volumes, func(want corev1.Volume) bool { return want.Name == volume.Name }) {
				wantPod.Volumes = append(wantPod.Volumes, volume)
			}
		}
		for i, container := range dep.Spec.Template.Spec.Containers {
			for _, mount := range container.VolumeMounts {
				if mount.Name == "github-auth" || mount.Name == bridgeVolume || manifest.IsProgramVolume(mount.Name) {
					continue
				}
				if !slices.ContainsFunc(wantPod.Containers[i].VolumeMounts, func(want corev1.VolumeMount) bool { return want.MountPath == mount.MountPath }) {
					wantPod.Containers[i].VolumeMounts = append(wantPod.Containers[i].VolumeMounts, mount)
				}
			}
		}
	} else {
		if _, err := validateLiveDeploymentStorageLayout(manifest, dep, refs.StorageLayoutVersion, true); err != nil {
			return result, fmt.Errorf("%w: %v", environment.ErrSpecDrift, err)
		}
	}
	if !configOnly {
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return result, err
		}
		if err := c.readPaseoIdentity(ctx, spec); err != nil {
			return result, err
		}
	}
	// Reuse PVC checks only if the Resume preflight found all selected claims
	// and no Deployment had to be restored since that observation.
	if !reuseDeployment || retained.missingPVC {
		// Classify roles against the untouched live template before changing its target.
		mountedRoles, err := residentVolumeClaimsWith(manifest, dep.Spec.Template.Spec)
		if err != nil {
			return result, err
		}
		defs := selectedPVCsWith(manifest, spec)
		for i := range bundle.PVCs {
			wantPVC := &bundle.PVCs[i]
			pvc, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, wantPVC.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				if _, mounted := mountedRoles[defs[i].role]; mounted || configOnly || (defs[i].role == "worker-content" && !spec.WorkerContentPending) {
					return result, fmt.Errorf("%w: pvc %s", environment.ErrObjectNotFound, wantPVC.Name)
				}
				// First supply of a newly selected role (for example omp-state) on an
				// explicit whole-group target. A role the live Pod already mounts is
				// data loss and fails above.
				if _, createErr := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Create(ctx, wantPVC, metav1.CreateOptions{}); createErr != nil {
					return result, fmt.Errorf("create newly selected pvc %s: %w", wantPVC.Name, classifyProvisionError("pvc "+wantPVC.Name, createErr))
				}
				result.Changed = true
				continue
			}
			if err != nil {
				return result, fmt.Errorf("get pvc for reconcile: %w", err)
			}
			if err := verifyOwnership("pvc", pvc.Name, pvc.Labels, ownership); err != nil {
				return result, classifyProvisionError("pvc "+pvc.Name, err)
			}
			if spec.ExistingRefs == nil && (!reflect.DeepEqual(pvc.Spec.AccessModes, wantPVC.Spec.AccessModes) || !reflect.DeepEqual(pvc.Spec.Resources.Requests, wantPVC.Spec.Resources.Requests)) {
				return result, fmt.Errorf("%w: pvc %s immutable spec drift", environment.ErrSpecDrift, pvc.Name)
			}
		}
	}
	depChanged := false
	templateChanged := false
	strategyChanged := false
	replicasChanged := false
	if bridgeTarget && dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		dep.Spec.Strategy = bundle.Deployment.Spec.Strategy
		depChanged = true
		strategyChanged = true
	}
	if mergeLabelsInto(&dep.Labels, bundle.Deployment.Labels) {
		depChanged = true
	}
	if bundle.Deployment.Annotations[AnnotationStorageLayoutVersion] == environment.StorageLayoutV2 &&
		dep.Annotations[AnnotationStorageLayoutVersion] != environment.StorageLayoutV2 {
		if dep.Annotations == nil {
			dep.Annotations = map[string]string{}
		}
		dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
		depChanged = true
	}
	livePod, wantPod := &dep.Spec.Template.Spec, bundle.Deployment.Spec.Template.Spec
	podChanged := podFieldsDrift(*livePod, wantPod) || volumeReferencesDrift(livePod.Volumes, wantPod.Volumes, spec.ContainerID)
	if podChanged {
		mergePodSpecIntoWith(manifest, livePod, wantPod)
		depChanged = true
		templateChanged = true
	}
	if !reflect.DeepEqual(dep.Spec.Replicas, bundle.Deployment.Spec.Replicas) {
		dep.Spec.Replicas = bundle.Deployment.Spec.Replicas
		depChanged = true
		replicasChanged = true
	}
	if mergeLabelsInto(&dep.Spec.Template.Labels, bundle.Deployment.Spec.Template.Labels) {
		depChanged = true
		templateChanged = true
	}
	if _, labeled := dep.Spec.Template.Labels["agentplatform.io/worker-terminal"]; labeled &&
		bundle.Deployment.Spec.Template.Labels["agentplatform.io/worker-terminal"] == "" {
		delete(dep.Spec.Template.Labels, "agentplatform.io/worker-terminal")
		depChanged = true
		templateChanged = true
	}
	if mergeLabelsInto(&dep.Spec.Template.Annotations, bundle.Deployment.Spec.Template.Annotations) {
		depChanged = true
		templateChanged = true
	}
	if spec.GHVersion == "" {
		if _, exists := dep.Spec.Template.Annotations["agentplatform.io/gh-version"]; exists {
			delete(dep.Spec.Template.Annotations, "agentplatform.io/gh-version")
			depChanged = true
			templateChanged = true
		}
	}
	if spec.LarkVersion == "" {
		if _, exists := dep.Spec.Template.Annotations["agentplatform.io/lark-version"]; exists {
			delete(dep.Spec.Template.Annotations, "agentplatform.io/lark-version")
			depChanged = true
			templateChanged = true
		}
	}
	if _, exists := dep.Spec.Template.Annotations["agentplatform.io/worker-skills-version"]; exists && spec.WorkerSkillsVersion == "" {
		delete(dep.Spec.Template.Annotations, "agentplatform.io/worker-skills-version")
		depChanged = true
		templateChanged = true
	}
	if _, exists := dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"]; exists && spec.OMPCustomImageVolumeVersion == "" {
		delete(dep.Spec.Template.Annotations, "agentplatform.io/omp-custom-image-volume-version")
		depChanged = true
		templateChanged = true
	}
	// A template change already replaces the Pod. Install the current layout
	// even when only template labels or annotations triggered that replacement.
	if templateChanged && !podChanged && volumesDrift(livePod.Volumes, wantPod.Volumes) {
		mergeVolumesIntoWith(manifest, &livePod.Volumes, wantPod.Volumes)
	}
	var revokeErr error
	podOrReplicaChanged := templateChanged || strategyChanged || replicasChanged
	if !configOnly && (oldBridge || bridgeTarget) && (podOrReplicaChanged || released) {
		revokeErr = c.withdrawBridgeTarget(ctx, spec.ContainerID)
		if revokeErr != nil && !released {
			return result, revokeErr
		}
	}
	if depChanged && !configOnly {
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return result, errors.Join(revokeErr, fmt.Errorf("reconcile deployment: %w", classifyRetainedError("deployment", err)))
		}
		result.Changed = true
	}
	if !configOnly && (oldBridge || bridgeTarget) && (released || templateChanged && oldBridge) {
		if err := errors.Join(revokeErr, c.removeBridgeLeaf(ctx, refs)); err != nil {
			return result, err
		}
	}

	var svc *corev1.Service
	if mode == reconcileWorker && !result.Changed {
		svc = retained.service
	}
	if svc == nil {
		svc, err = c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return result, fmt.Errorf("%w: service %s", environment.ErrObjectNotFound, bundle.Service.Name)
		}
		if err != nil {
			return result, fmt.Errorf("get service for reconcile: %w", err)
		}
		if err := verifyOwnership("service", svc.Name, svc.Labels, ownership); err != nil {
			return result, err
		}
	}
	serviceChanged := mergeLabelsInto(&svc.Labels, bundle.Service.Labels)
	if servicePortsDrift(svc.Spec.Ports, bundle.Service.Spec.Ports) {
		mergeServicePortsInto(&svc.Spec.Ports, bundle.Service.Spec.Ports)
		serviceChanged = true
	}
	if !reflect.DeepEqual(svc.Spec.Selector, bundle.Service.Spec.Selector) {
		svc.Spec.Selector = bundle.Service.Spec.Selector
		serviceChanged = true
	}
	if serviceChanged && !configOnly {
		if _, err := c.clientset.CoreV1().Services(c.namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
			return result, fmt.Errorf("reconcile service: %w", classifyRetainedError("service", err))
		}
		result.Changed = true
	}

	var retainedCM *corev1.ConfigMap
	if mode == reconcileWorker && !result.Changed {
		retainedCM = retained.configMap
	}
	return c.finishReconcile(ctx, bundle, retainedCM, ownership, result, configOnly, spec.OMPModelsChanged)
}

func (c *Client) finishReconcile(ctx context.Context, bundle *renderedBundle, cm *corev1.ConfigMap, ownership map[string]string, result environment.ReconcileResult, configOnly, modelsChanged bool) (environment.ReconcileResult, error) {
	if cm == nil {
		// A Pod or Service write may have intervened since the retained preflight.
		var err error
		cm, err = c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bundle.ConfigMap.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return result, fmt.Errorf("%w: configmap %s", environment.ErrObjectNotFound, bundle.ConfigMap.Name)
		}
		if err != nil {
			return result, fmt.Errorf("get configmap for reconcile: %w", err)
		}
		if err := verifyOwnership("configmap", cm.Name, cm.Labels, ownership); err != nil {
			return result, err
		}
	}
	configMapChanged := mergeLabelsInto(&cm.Labels, bundle.ConfigMap.Labels)
	dataChanged := !reflect.DeepEqual(cm.Data, bundle.ConfigMap.Data)
	if dataChanged {
		cm.Data = bundle.ConfigMap.Data
		configMapChanged = true
	}
	if configMapChanged {
		if _, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			return result, fmt.Errorf("reconcile configmap: %w", classifyRetainedError("configmap", err))
		}
		result.Changed = true
		result.ConfigMapChanged = true
	}

	if configOnly && !result.ConfigMapChanged {
		if modelsChanged {
			c.refreshProjection(ctx, ownership)
		}
		return result, nil
	}

	// Preserve the final loss/ownership observation after external writes. Never
	// create a replacement data volume after publishing the new Pod target.
	for _, want := range bundle.PVCs {
		pvc, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, want.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return result, fmt.Errorf("%w: pvc %s", environment.ErrObjectNotFound, want.Name)
		}
		if err != nil {
			return result, fmt.Errorf("confirm reconciled pvc: %w", err)
		}
		if err := verifyOwnership("pvc", pvc.Name, pvc.Labels, ownership); err != nil {
			return result, err
		}
	}
	if configOnly && (dataChanged || modelsChanged) {
		c.refreshProjection(ctx, ownership)
	}
	return result, nil
}

func selectorTemplateMatches(selector *metav1.LabelSelector, labels map[string]string) bool {
	if selector == nil {
		return false
	}
	for key, value := range selector.MatchLabels {
		if labels[key] != value {
			return false
		}
	}
	return true
}

// selectorMatches 对拍用子集语义（want ⊆ got，review #94 F1）：平台创建对象
// 恒为全等（相等是子集特例）；baseline 存量双键（app legacy + worker）包含
// 期望单键（worker）——adopt 后 reconcile 不误判 spec_drift。selector 不可变
// （apiserver 层挡死），「被改宽」本就无检测面，子集化无损失。
func selectorMatches(got, want *metav1.LabelSelector) bool {
	if got == nil || want == nil {
		return got == want
	}
	for k, v := range want.MatchLabels {
		if got.MatchLabels[k] != v {
			return false
		}
	}
	if len(want.MatchExpressions) > 0 {
		return reflect.DeepEqual(got.MatchExpressions, want.MatchExpressions)
	}
	return true
}

// podSpecDrifts 只比较渲染模板真正设置的白名单字段（对齐 issue #85 的修复面：
// 镜像/env/command/args/volumeMounts/resources，外加 volumes、ports 与探针的受管字段）。
// apiserver 会给提交后的对象注入默认值（dnsPolicy/restartPolicy/schedulerName/
// terminationGracePeriodSeconds/serviceAccountName、probe 计数、protocol: TCP、
// terminationMessagePath 等），整体 DeepEqual 会把默认值当 drift，导致每轮
// 空转 Update 与审计刷量（VPS live 实测发现），因此对拍范围排除非渲染面字段。
func podSpecDrifts(live, want corev1.PodSpec) bool {
	return podFieldsDrift(live, want) || volumesDrift(live.Volumes, want.Volumes)
}

func podFieldsDrift(live, want corev1.PodSpec) bool {
	if !reflect.DeepEqual(live.HostUsers, want.HostUsers) {
		return true
	}
	// automount 是本模板显式设置的字段（false）；存量 Deployment 为 nil。
	// 必须纳入对拍，否则已存在的 worker 永远收敛不到期望值。
	if !reflect.DeepEqual(live.AutomountServiceAccountToken, want.AutomountServiceAccountToken) {
		return true
	}
	if len(live.InitContainers) != len(want.InitContainers) {
		return true
	}
	for i := range want.InitContainers {
		lc, wc := &live.InitContainers[i], &want.InitContainers[i]
		if lc.Name != wc.Name || lc.Image != wc.Image ||
			!reflect.DeepEqual(lc.Command, wc.Command) || !reflect.DeepEqual(lc.Args, wc.Args) ||
			!reflect.DeepEqual(lc.VolumeMounts, wc.VolumeMounts) || !reflect.DeepEqual(lc.Resources, wc.Resources) {
			return true
		}
	}
	if len(live.Containers) != len(want.Containers) {
		return true
	}
	for i := range want.Containers {
		lc, wc := &live.Containers[i], &want.Containers[i]
		if lc.Name != wc.Name || lc.Image != wc.Image || lc.ImagePullPolicy != wc.ImagePullPolicy ||
			!reflect.DeepEqual(lc.Command, wc.Command) || !reflect.DeepEqual(lc.Args, wc.Args) ||
			workerEnvDrifts(lc.Env, wc.Env) || !reflect.DeepEqual(lc.Resources, wc.Resources) ||
			!reflect.DeepEqual(lc.VolumeMounts, wc.VolumeMounts) ||
			procMountOf(lc.SecurityContext) != procMountOf(wc.SecurityContext) ||
			containerPortsDrift(lc.Ports, wc.Ports) ||
			probeDrifts(lc.LivenessProbe, wc.LivenessProbe) || probeDrifts(lc.ReadinessProbe, wc.ReadinessProbe) {
			return true
		}
	}
	return false
}

func workerEnvDrifts(live, want []corev1.EnvVar) bool {
	// The renderer appends POD_UID. Its absence alone must not restart an
	// existing Worker; the next Pod spec change or explicit restart installs it.
	if len(want) == len(live)+1 && want[len(want)-1].Name == workerPodUIDEnv {
		want = want[:len(want)-1]
	}
	return !reflect.DeepEqual(live, want)
}

// Compare only owned probe fields; kube-apiserver defaults must not cause rollouts.
func probeDrifts(live, want *corev1.Probe) bool {
	if live == nil || want == nil {
		return (live == nil) != (want == nil)
	}
	liveHandler, wantHandler := live.ProbeHandler.DeepCopy(), want.ProbeHandler.DeepCopy()
	for _, handler := range []*corev1.ProbeHandler{liveHandler, wantHandler} {
		if handler.HTTPGet != nil && handler.HTTPGet.Scheme == "" {
			handler.HTTPGet.Scheme = corev1.URISchemeHTTP
		}
	}
	return !reflect.DeepEqual(liveHandler, wantHandler) || live.InitialDelaySeconds != want.InitialDelaySeconds || live.PeriodSeconds != want.PeriodSeconds
}

// procMountOf 获取 procMount；未设置时返回空值。
func procMountOf(sc *corev1.SecurityContext) corev1.ProcMountType {
	if sc == nil || sc.ProcMount == nil {
		return ""
	}
	return *sc.ProcMount
}

// volumesDrift 只比较渲染面引用（volume name、PVC claimName、ConfigMap name）。
// apiserver 会给 ConfigMap/Secret volume 注入 DefaultMode=420 等默认值，整体
// DeepEqual 会误判（VPS live 复验第二轮发现）。
func volumesDrift(live, want []corev1.Volume) bool {
	return volumeReferencesDrift(live, want, "")
}

func volumeReferencesDrift(live, want []corev1.Volume, legacyBridgeID string) bool {
	if len(live) != len(want) {
		return true
	}
	for i := range want {
		if live[i].Name != want[i].Name {
			return true
		}
		// Only reconcile may retain an older credential layout. Comparing an
		// actual Pod with its Deployment must still require the same layout.
		// Retain pre-upgrade optional 2-source shared MCP projections on enabled
		// Workers until an explicit template replacement, while still converging
		// required MCP mounts and stripping shared mounts on disabled Workers.
		if legacyBridgeID != "" && want[i].Name == bridgeVolume &&
			(matchesBridgeCredentials(live[i], legacyBridgeID, false) ||
				want[i].Projected != nil && sameBridgeVolume(live[i], legacySharedMCPBridgeCredentials(legacyBridgeID))) {
			continue
		}
		if !sameVolumeReference(live[i], want[i]) {
			return true
		}
	}
	return false
}

func retainCodexAssetCopy(manifest residentagents.Manifest, live, want *corev1.PodSpec) {
	if len(live.InitContainers) == 0 {
		return
	}
	agent, ok := manifest.Lookup("codex")
	if !ok || agent.Delivery.Mode != residentagents.DeliveryImageVolume {
		return
	}
	d := agent.Delivery
	var source *corev1.Container
	for i := range live.InitContainers {
		if live.InitContainers[i].Name == d.InitContainerName {
			if source != nil {
				return
			}
			source = &live.InitContainers[i]
		}
	}
	if source == nil || !validProgramCopy(*live, d, *source) {
		return
	}
	for i := range want.Volumes {
		v := &want.Volumes[i]
		if v.Name != d.VolumeName || v.Image == nil || v.Image.Reference != source.Image {
			continue
		}
		// Codex precedes OMP even when the renderer already added a Custom
		// exporter. Rebuild managed fields, never replay a live command.
		worker := &want.Containers[0]
		want.InitContainers = slices.Insert(want.InitContainers, 0, corev1.Container{
			Name: d.InitContainerName, Image: v.Image.Reference,
			Command: []string{"/usr/local/bin/export-agent-assets"}, Args: []string{d.MountPath},
			VolumeMounts: []corev1.VolumeMount{{Name: d.VolumeName, MountPath: d.MountPath}},
			Resources:    *worker.Resources.DeepCopy(),
		})
		v.VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		for j := range worker.VolumeMounts {
			if worker.VolumeMounts[j].Name == d.VolumeName {
				worker.VolumeMounts[j].SubPath = ""
			}
		}
		return
	}
}

// mergeVolumesInto 仅对齐渲染面引用，保留 DefaultMode 等集群默认值。
func mergeVolumesInto(live *[]corev1.Volume, want []corev1.Volume) {
	mergeVolumesIntoWith(residentagents.Default(), live, want)
}

func mergeVolumesIntoWith(manifest residentagents.Manifest, live *[]corev1.Volume, want []corev1.Volume) {
	if len(*live) != len(want) {
		*live = want
		return
	}
	for i := range want {
		if want[i].Name == "github-auth" || want[i].Name == bridgeVolume || manifest.IsProgramVolume(want[i].Name) {
			// These volumes can change their source type or image reference.
			(*live)[i] = *want[i].DeepCopy()
			continue
		}
		(*live)[i].Name = want[i].Name
		if lp, wp := (*live)[i].PersistentVolumeClaim, want[i].PersistentVolumeClaim; lp != nil && wp != nil {
			lp.ClaimName = wp.ClaimName
		}
		if lc, wc := (*live)[i].ConfigMap, want[i].ConfigMap; lc != nil && wc != nil {
			lc.Name = wc.Name
		}
		if ws, ww := (*live)[i].Secret, want[i].Secret; ws != nil && ww != nil {
			ws.SecretName = ww.SecretName
		}
		if wp := want[i].Projected; wp != nil {
			(*live)[i].Projected = wp.DeepCopy()
		}
		if wi := want[i].Image; wi != nil {
			(*live)[i].Image = wi.DeepCopy()
		}
	}
}

// containerPortsDrift 忽略 apiserver 注入的默认 protocol（渲染未显式设置时不比较）。
func containerPortsDrift(live, want []corev1.ContainerPort) bool {
	if len(live) != len(want) {
		return true
	}
	for i := range want {
		if live[i].Name != want[i].Name || live[i].ContainerPort != want[i].ContainerPort ||
			live[i].HostPort != want[i].HostPort {
			return true
		}
		if want[i].Protocol != "" && live[i].Protocol != want[i].Protocol {
			return true
		}
	}
	return false
}

// mergePodSpecInto 把渲染期望的白名单字段合并进 live spec，保留 apiserver 注入
// 的默认值（probe 默认计数，以及 securityContext 中除 procMount 外的字段，维持集群现值）。
func mergePodSpecInto(live *corev1.PodSpec, want corev1.PodSpec) {
	mergePodSpecIntoWith(residentagents.Default(), live, want)
}

func mergePodSpecIntoWith(manifest residentagents.Manifest, live *corev1.PodSpec, want corev1.PodSpec) {
	live.HostUsers = want.HostUsers
	// automount 是模板显式设置的字段（false）；存量 Deployment 为 nil。
	// 必须在此合并，否则 drift 检测到了也写不回去，worker 永远收敛不到期望值。
	live.AutomountServiceAccountToken = want.AutomountServiceAccountToken
	mergeVolumesIntoWith(manifest, &live.Volumes, want.Volumes)
	live.InitContainers = want.InitContainers
	if len(live.Containers) != len(want.Containers) {
		live.Containers = want.Containers
		return
	}
	for i := range want.Containers {
		lc, wc := &live.Containers[i], &want.Containers[i]
		lc.Name = wc.Name
		lc.Image = wc.Image
		lc.ImagePullPolicy = wc.ImagePullPolicy
		lc.Command = wc.Command
		lc.Args = wc.Args
		lc.Env = wc.Env
		lc.Resources = wc.Resources
		lc.VolumeMounts = wc.VolumeMounts
		if probeDrifts(lc.LivenessProbe, wc.LivenessProbe) {
			lc.LivenessProbe = wc.LivenessProbe.DeepCopy()
		}
		if probeDrifts(lc.ReadinessProbe, wc.ReadinessProbe) {
			lc.ReadinessProbe = wc.ReadinessProbe.DeepCopy()
		}
		if wc.SecurityContext != nil {
			if lc.SecurityContext == nil {
				lc.SecurityContext = &corev1.SecurityContext{}
			}
			lc.SecurityContext.ProcMount = wc.SecurityContext.ProcMount
		}
		if len(lc.Ports) != len(wc.Ports) {
			lc.Ports = wc.Ports
			continue
		}
		for j := range wc.Ports {
			lc.Ports[j].Name = wc.Ports[j].Name
			lc.Ports[j].ContainerPort = wc.Ports[j].ContainerPort
			lc.Ports[j].HostPort = wc.Ports[j].HostPort
			if wc.Ports[j].Protocol != "" {
				lc.Ports[j].Protocol = wc.Ports[j].Protocol
			}
		}
	}
}

// servicePortsDrift 同 containerPortsDrift：忽略注入的默认 protocol。
func servicePortsDrift(live, want []corev1.ServicePort) bool {
	if len(live) != len(want) {
		return true
	}
	for i := range want {
		if live[i].Name != want[i].Name || live[i].Port != want[i].Port ||
			live[i].TargetPort.String() != want[i].TargetPort.String() {
			return true
		}
		if want[i].Protocol != "" && live[i].Protocol != want[i].Protocol {
			return true
		}
	}
	return false
}

// mergeServicePortsInto 仅修 Service port 的渲染面字段，保留默认 protocol。
func mergeServicePortsInto(live *[]corev1.ServicePort, want []corev1.ServicePort) {
	if len(*live) != len(want) {
		*live = want
		return
	}
	for i := range want {
		(*live)[i].Name = want[i].Name
		(*live)[i].Port = want[i].Port
		(*live)[i].TargetPort = want[i].TargetPort
		if want[i].Protocol != "" {
			(*live)[i].Protocol = want[i].Protocol
		}
	}
}

func mergeLabelsInto(dst *map[string]string, src map[string]string) bool {
	if len(src) == 0 {
		return false
	}
	if *dst == nil {
		*dst = make(map[string]string, len(src))
	}
	changed := false
	for key, value := range src {
		if (*dst)[key] != value {
			(*dst)[key] = value
			changed = true
		}
	}
	return changed
}

// ListManaged 列出所有带平台 managed-by 标签的对象（五类：Deployment/
// Service/ConfigMap/PVC/owned ipc Secret），并按 container-id 聚合。
func (c *Client) ListManaged(ctx context.Context) ([]environment.ObjectRefs, error) {
	selector := LabelManagedBy + "=" + ManagedByValue
	groups := make(map[string]*environment.ObjectRefs)
	get := func(id string) *environment.ObjectRefs {
		ref := groups[id]
		if ref == nil {
			// 对象名由 container ID 确定；即使 Deployment 缺失，孤儿的
			// service/configmap/pvc 仍可用该 ID 做归属校验。
			ref = &environment.ObjectRefs{Namespace: c.namespace, ContainerID: id, Deployment: id}
			groups[id] = ref
		}
		return ref
	}
	deps, err := c.clientset.AppsV1().Deployments(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list managed deployments: %w", err)
	}
	for _, obj := range deps.Items {
		if id := obj.Labels[LabelContainerID]; id != "" {
			get(id).Deployment = obj.Name
		}
	}
	services, err := c.clientset.CoreV1().Services(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list managed services: %w", err)
	}
	for _, obj := range services.Items {
		if id := obj.Labels[LabelContainerID]; id != "" {
			get(id).Service = obj.Name
		}
	}
	configMaps, err := c.clientset.CoreV1().ConfigMaps(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list managed configmaps: %w", err)
	}
	for _, obj := range configMaps.Items {
		if id := obj.Labels[LabelContainerID]; id != "" {
			get(id).ConfigMap = obj.Name
		}
	}
	secrets, err := c.clientset.CoreV1().Secrets(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list managed secrets: %w", err)
	}
	for _, obj := range secrets.Items {
		if id := obj.Labels[LabelContainerID]; id != "" {
			switch obj.Name {
			case environment.IPCSecretName(id):
				get(id).Secret = obj.Name
			case environment.PaseoIdentitySecretName(id):
				get(id).IdentitySecret = obj.Name
			case OMPModelsSecretName(id), id + "-mcp", id + "-lark":
				// Discoverable even when it is the only surviving object.
				get(id)
			}
		}
	}
	pvcs, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list managed pvcs: %w", err)
	}
	for _, obj := range pvcs.Items {
		if id := obj.Labels[LabelContainerID]; id != "" {
			ref := get(id)
			ref.PVCs = append(ref.PVCs, obj.Name)
		}
	}
	result := make([]environment.ObjectRefs, 0, len(groups))
	for _, ref := range groups {
		result = append(result, *ref)
	}
	slices.SortFunc(result, func(a, b environment.ObjectRefs) int { return strings.Compare(a.Deployment, b.Deployment) })
	return result, nil
}

// MarkOrphan 幂等地为已知平台对象添加 orphan 标记；不存在对象跳过。
func (c *Client) MarkOrphan(ctx context.Context, ref environment.ObjectRefs) (bool, error) {
	if err := c.checkRef(ref); err != nil {
		return false, err
	}
	containerID := ref.ContainerID
	if containerID == "" {
		containerID = ref.Deployment
	}
	changed := false
	mark := func(obj metav1.Object) bool {
		labels := obj.GetLabels()
		if labels[LabelOrphan] == "true" {
			return false
		}
		if labels == nil {
			labels = map[string]string{}
		}
		labels[LabelOrphan] = "true"
		obj.SetLabels(labels)
		return true
	}

	if ref.Deployment != "" {
		obj, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return changed, fmt.Errorf("get orphan deployment: %w", err)
		}
		if err == nil {
			if err := verifyOwnership("deployment", obj.Name, obj.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID}); err != nil {
				return changed, err
			}
			if mark(obj) {
				if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
					return changed, fmt.Errorf("mark orphan deployment: %w", err)
				}
				changed = true
			}
		}
	}
	if ref.Service != "" {
		obj, err := c.clientset.CoreV1().Services(c.namespace).Get(ctx, ref.Service, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return changed, fmt.Errorf("get orphan service: %w", err)
		}
		if err == nil {
			if err := verifyOwnership("service", obj.Name, obj.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID}); err != nil {
				return changed, err
			}
			if mark(obj) {
				if _, err := c.clientset.CoreV1().Services(c.namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
					return changed, fmt.Errorf("mark orphan service: %w", err)
				}
				changed = true
			}
		}
	}
	if ref.ConfigMap != "" {
		obj, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, ref.ConfigMap, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return changed, fmt.Errorf("get orphan configmap: %w", err)
		}
		if err == nil {
			if err := verifyOwnership("configmap", obj.Name, obj.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID}); err != nil {
				return changed, err
			}
			if mark(obj) {
				if _, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
					return changed, fmt.Errorf("mark orphan configmap: %w", err)
				}
				changed = true
			}
		}
	}
	for _, name := range claimNames(&ref) {
		obj, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return changed, fmt.Errorf("get orphan pvc: %w", err)
		}
		if err == nil {
			if err := verifyOwnership("pvc", obj.Name, obj.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID}); err != nil {
				return changed, err
			}
			if mark(obj) {
				if _, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
					return changed, fmt.Errorf("mark orphan pvc: %w", err)
				}
				changed = true
			}
		}
	}
	var secretNames []string
	if ref.IdentitySecret != "" {
		secretNames = append(secretNames, ref.IdentitySecret)
	}
	if ref.Secret != "" && ref.Secret != ref.IdentitySecret {
		secretNames = append(secretNames, ref.Secret)
	}
	if omp := OMPModelsSecretName(containerID); omp != ref.Secret && omp != ref.IdentitySecret {
		secretNames = append(secretNames, omp)
	}
	secretNames = append(secretNames, containerID+"-mcp", containerID+"-lark")
	for _, name := range secretNames {
		obj, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return changed, fmt.Errorf("get orphan secret: %w", err)
		}
		if err == nil {
			if err := verifyOwnership("secret", obj.Name, obj.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID}); err != nil {
				return changed, err
			}
			if mark(obj) {
				if _, err := c.clientset.CoreV1().Secrets(c.namespace).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
					return changed, fmt.Errorf("mark orphan secret: %w", err)
				}
				changed = true
			}
		}
	}
	return changed, nil
}
