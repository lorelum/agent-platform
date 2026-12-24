package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Client environment.WorkerOperator 的 client-go 实现（issue #81）。
// 构造入参是项目自有配置值——rest.Config 不出现在装配边界，cmd/control-plane
// 从 config.Config 做字段映射即可，不需要 import client-go。
type Client struct {
	clientset       kubernetes.Interface
	runReads        kubernetes.Interface
	bridgeReads     kubernetes.Interface
	bridgeAdmission kubernetes.Interface
	namespace       string
	restCfg         *rest.Config
	httpClient      *http.Client
	bridge          *bridgeTrust
	bridgeDial      func(context.Context, string, string) (net.Conn, error)
	admissionBridge bridgeAdmissionFlights
	bridgeWriteOnce sync.Once
	bridgeWriteSem  chan struct{}
	bridgeWriteSeq  atomic.Uint64
	manifest        residentagents.Manifest
}

func (c *Client) agentManifest() residentagents.Manifest {
	if c.manifest.Len() == 0 {
		return residentagents.Default()
	}
	return c.manifest
}

// ClientAuth 集群访问认证（client 与 RESTLogReader 共用，同一套语义——#132）：
// BearerToken（host 形态 env 注入）与 BearerTokenFile（in-cluster ServiceAccount
// 投影文件，kubelet ~1h 轮换，读取侧自动跟随）二选一，互斥 fail-closed。
type ClientAuth struct {
	BearerToken     string
	BearerTokenFile string
}

// validate 确保恰好一个认证来源；双设时实际生效者不可判定，双缺同 fail-closed。
func (a ClientAuth) validate() error {
	if a.BearerToken == "" && a.BearerTokenFile == "" {
		return errors.New("Kubernetes 认证缺失（Bearer token 或 token 文件）")
	}
	if a.BearerToken != "" && a.BearerTokenFile != "" {
		return errors.New("Kubernetes 认证互斥：BearerToken 与 BearerTokenFile 不得同时设置")
	}
	return nil
}

// NewClient 从集群访问参数构造 environment.WorkerOperator。校验与 NewRESTLogReader
// 同源（parseAPIURL / namespace / ClientAuth，fail-closed）；认证形态由 ClientAuth 提供。
func NewClient(apiURL string, auth ClientAuth, caFile, namespace string) (*Client, error) {
	if _, err := parseAPIURL(apiURL); err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	if err := auth.validate(); err != nil {
		return nil, err
	}
	cfg := &rest.Config{Host: apiURL}
	cfg.WrapTransport = func(base http.RoundTripper) http.RoundTripper {
		return githubSaveTransport{base: base}
	}
	if auth.BearerTokenFile != "" {
		// 投影 token 轮换后由 client-go 自动重载（rest.Config.BearerTokenFile）
		cfg.BearerTokenFile = auth.BearerTokenFile
	} else {
		cfg.BearerToken = auth.BearerToken
	}
	if caFile != "" {
		cfg.TLSClientConfig.CAFile = caFile
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes transport: %w", err)
	}
	// Explicit QPS/Burst gives lifecycle operations a shared Clientset limiter
	// while keeping watches, mutations and reads bounded on the shared HTTP transport.
	lifecycleConfig := rest.CopyConfig(cfg)
	lifecycleConfig.QPS, lifecycleConfig.Burst = 20, 40
	cs, err := kubernetes.NewForConfigAndClient(lifecycleConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes clientset: %w", err)
	}
	// Eight Runs can each resolve five objects per two-second pass. Give
	// these bounded reads their own limiter; watches and mutations keep the
	// normal budget and all clients share the authenticated HTTP transport.
	runConfig := rest.CopyConfig(cfg)
	runConfig.QPS, runConfig.Burst = 20, 16
	runReads, err := kubernetes.NewForConfigAndClient(runConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes Agent Run reader: %w", err)
	}
	// Foreground cold admission and reconnects keep their own protected read
	// budget so lifecycle reconciliation, periodic bridge sync and Custom
	// long-poll history reads cannot exhaust admission tokens.
	admissionConfig := rest.CopyConfig(cfg)
	admissionConfig.QPS, admissionConfig.Burst = 20, 40
	bridgeAdmission, err := kubernetes.NewForConfigAndClient(admissionConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes Worker bridge admission reader: %w", err)
	}
	// Periodic bridge publication verification and Custom history/long-poll
	// checks share a dedicated background read budget (30 Workers + 10 active
	// 4s Custom long-polls draw ~20 QPS steady; 30/60 keeps ~50% headroom).
	bridgeConfig := rest.CopyConfig(cfg)
	bridgeConfig.QPS, bridgeConfig.Burst = 30, 60
	bridgeReads, err := kubernetes.NewForConfigAndClient(bridgeConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes Worker bridge reader: %w", err)
	}
	return &Client{
		clientset:       cs,
		runReads:        runReads,
		bridgeReads:     bridgeReads,
		bridgeAdmission: bridgeAdmission,
		namespace:       namespace,
		restCfg:         rest.CopyConfig(cfg),
		httpClient:      httpClient,
	}, nil
}

// NewClientWithClientset 以注入的 clientset 构造 Client（官方 fake 测试用；生产装配使用 NewClient）。
func NewClientWithClientset(cs kubernetes.Interface, namespace string) (*Client, error) {
	if cs == nil {
		return nil, errors.New("k8s: nil clientset")
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	return &Client{clientset: cs, namespace: namespace}, nil
}

// Provision 按身份 Secret → ConfigMap → PVC×3 → Service → owned IPC Secret → Deployment
// 顺序幂等创建。已存在且归属一致 → 校验即成功（不 patch spec，drift 修复归
// M2-b3）；归属不一致 → environment.ErrConflict；中途失败不回滚，重试从缺对象继续。
func (c *Client) Provision(ctx context.Context, spec environment.WorkerSpec) (environment.ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return environment.ObjectRefs{}, fmt.Errorf("%w: spec namespace %q 与 client 绑定的 %q 不符",
			environment.ErrInvalidSpec, spec.Namespace, c.namespace)
	}
	bundle, err := renderWorkerWith(c.agentManifest(), spec)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	refs := bundle.refs(spec.Namespace)
	if err := c.validateBridgeSupply(ctx, spec); err != nil {
		return refs, err
	}
	// Missing or mismatched instance models must fail before the first cluster
	// write; the projected Secret is instance-owned, never refilled from a template.
	if err := c.readOMPModels(ctx, spec); err != nil {
		return refs, err
	}
	if err := c.provisionPaseoPassword(ctx, spec, bundle); err != nil {
		return refs, err
	}
	if err := c.provisionPaseoIdentity(ctx, spec, bundle); err != nil {
		return refs, err
	}

	if err := c.ensureObject(ctx, "configmap", bundle.ConfigMap.Name, bundle.ConfigMap.Labels,
		func(ctx context.Context) (metav1.Object, error) {
			return c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bundle.ConfigMap.Name, metav1.GetOptions{})
		},
		func(ctx context.Context) error {
			_, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Create(ctx, &bundle.ConfigMap, metav1.CreateOptions{})
			return err
		},
	); err != nil {
		return refs, fmt.Errorf("provision configmap: %w", err)
	}
	for i := range bundle.PVCs {
		pvc := &bundle.PVCs[i]
		if err := c.ensureObject(ctx, "pvc "+pvc.Name, pvc.Name, pvc.Labels,
			func(ctx context.Context) (metav1.Object, error) {
				return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, pvc.Name, metav1.GetOptions{})
			},
			func(ctx context.Context) error {
				_, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Create(ctx, pvc, metav1.CreateOptions{})
				return err
			},
		); err != nil {
			return refs, fmt.Errorf("provision pvc: %w", err)
		}
	}
	if err := c.ensureObject(ctx, "service", bundle.Service.Name, bundle.Service.Labels,
		func(ctx context.Context) (metav1.Object, error) {
			return c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
		},
		func(ctx context.Context) error {
			_, err := c.clientset.CoreV1().Services(c.namespace).Create(ctx, &bundle.Service, metav1.CreateOptions{})
			return err
		},
	); err != nil {
		return refs, fmt.Errorf("provision service: %w", err)
	}
	// owned IPC Secret 先建（ADR 0005 决策 4）：Deployment 卷以目录投影引用它，
	// 缺失则 Pod 永不启动。幂等重入语义见 GetOrCreateIPCToken（读回复用不覆盖）。
	if _, err := c.GetOrCreateIPCToken(ctx, spec.ContainerID); err != nil {
		return refs, fmt.Errorf("provision ipc secret: %w", err)
	}
	if err := c.ensureDeployment(ctx, &bundle.Deployment); err != nil {
		return refs, fmt.Errorf("provision deployment: %w", err)
	}
	return refs, nil
}

// ensureDeployment deployment 专属 ensure（#117 wake 修复）：其余对象「存在即
// 成功」，deployment 存在时还要对齐 replicas——Wake 的重供给（CAS running →
// workerSpec replicas=1 → Provision）靠这一步把 0 副本扩回 1；只动 replicas，
// 其余字段漂移仍归 Reconcile 白名单对拍（职责不重叠）。
func (c *Client) ensureDeployment(ctx context.Context, want *appsv1.Deployment) error {
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, want, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create deployment: %w", classifyProvisionError("deployment", err))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deployment: %w", classifyProvisionError("deployment", err))
	}
	if err := verifyOwnership("deployment", dep.Name, dep.Labels, want.Labels); err != nil {
		return classifyProvisionError("deployment", err)
	}
	if err := validatePaseoIdentityMount(dep, want.Labels[LabelContainerID]); err != nil {
		return err
	}
	if _, err := validateLiveDeploymentStorageLayout(c.agentManifest(), dep, want.Annotations[AnnotationStorageLayoutVersion], false); err != nil {
		return fmt.Errorf("%w: %v", environment.ErrSpecDrift, err)
	}
	if !reflect.DeepEqual(dep.Spec.Replicas, want.Spec.Replicas) {
		replicas := want.Spec.Replicas
		dep.Spec.Replicas = replicas
		if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("scale deployment: %w", classifyProvisionError("deployment", err))
		}
	}
	return nil
}

// ensureObject 幂等确保：不存在 → 创建；存在 → 归属标签一致即成功（只校验
// 不 patch）；归属不一致 → environment.ErrConflict。
func (c *Client) ensureObject(ctx context.Context, what, name string, wantLabels map[string]string,
	get func(ctx context.Context) (metav1.Object, error),
	create func(ctx context.Context) error,
) error {
	obj, err := get(ctx)
	switch {
	case apierrors.IsNotFound(err):
		if err := create(ctx); err != nil {
			return fmt.Errorf("create %s: %w", what, classifyProvisionError(what, err))
		}
		return nil
	case err != nil:
		return fmt.Errorf("get %s: %w", what, classifyProvisionError(what, err))
	}
	if err := verifyOwnership(what, name, obj.GetLabels(), wantLabels); err != nil {
		return classifyProvisionError(what, err)
	}
	return nil
}

func classifyProvisionError(what string, err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if apierrors.IsForbidden(err) && (strings.Contains(lower, "quota") || strings.Contains(lower, "exceeded")) {
		return fmt.Errorf("%w: %v", environment.ErrQuotaExceeded, err)
	}
	if strings.HasPrefix(what, "pvc ") && (errors.Is(err, environment.ErrConflict) || apierrors.IsAlreadyExists(err)) {
		return fmt.Errorf("%w: %v", environment.ErrPVCConflict, err)
	}
	return err
}

// verifyOwnership 校验对象携带的归属标签与期望全部一致（遍历 want 的键：
// Provision/Adopt 传完整 platformLabels 四键，Delete 传 managed-by/
// container-id/worker 三键——environment.ObjectRefs 无 framework，container-id 已唯一
// 锚定归属）。不把陌生对象当成自己的。
func verifyOwnership(what, name string, got, want map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			return fmt.Errorf("%w: %s %q 的标签 %s=%q 与期望 %q 不符",
				environment.ErrConflict, what, name, k, got[k], want[k])
		}
	}
	return nil
}

// Adopt 显式接管：六类对象必须全部存在（缺失 → environment.ErrIncomplete）且归属标签
// 一致（不匹配 → environment.ErrConflict）。纯校验，不修改任何对象。
func (c *Client) Adopt(ctx context.Context, spec environment.WorkerSpec) (environment.ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return environment.ObjectRefs{}, fmt.Errorf("%w: spec namespace %q 与 client 绑定的 %q 不符",
			environment.ErrInvalidSpec, spec.Namespace, c.namespace)
	}
	manifest := c.agentManifest()
	bundle, err := renderWorkerWith(manifest, spec)
	if err != nil {
		return environment.ObjectRefs{}, err
	}
	refs := bundle.refs(spec.Namespace)
	want := platformLabels(spec)

	var liveSvc *corev1.Service
	targets := []struct {
		what string
		get  func() (metav1.Object, error)
	}{
		{"deployment " + bundle.Deployment.Name, func() (metav1.Object, error) {
			return c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
		}},
		{"service " + bundle.Service.Name, func() (metav1.Object, error) {
			svc, err := c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
			liveSvc = svc
			return svc, err
		}},
		{"configmap " + bundle.ConfigMap.Name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bundle.ConfigMap.Name, metav1.GetOptions{})
		}},
	}
	for i := range bundle.PVCs {
		pvc := bundle.PVCs[i]
		targets = append(targets, struct {
			what string
			get  func() (metav1.Object, error)
		}{"pvc " + pvc.Name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, pvc.Name, metav1.GetOptions{})
		}})
	}
	for _, t := range targets {
		obj, err := t.get()
		if apierrors.IsNotFound(err) {
			return refs, fmt.Errorf("%w: 缺少 %s", environment.ErrIncomplete, t.what)
		}
		if err != nil {
			return refs, fmt.Errorf("get %s: %w", t.what, err)
		}
		if err := verifyOwnership(t.what, obj.GetName(), obj.GetLabels(), want); err != nil {
			return refs, err
		}
	}
	dep, err := c.getDeployment(ctx, refs)
	if err != nil {
		return refs, err
	}
	if err := verifyOwnership("deployment", dep.Name, dep.Labels, want); err != nil {
		return refs, err
	}
	layoutVersion := refs.StorageLayoutVersion
	claims, err := validateLiveDeploymentStorageLayout(manifest, dep, layoutVersion, false)
	if err != nil {
		return refs, err
	}
	if !maps.Equal(claims, refs.VolumeClaims) {
		return refs, fmt.Errorf("%w: adopted deployment volume claims drifted from inspected refs", environment.ErrSpecDrift)
	}
	known := claimNames(&refs)
	configMapMatched := false
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && !slices.Contains(known, v.PersistentVolumeClaim.ClaimName) {
			return refs, fmt.Errorf("%w: adopted deployment has an unknown PVC %s", environment.ErrSpecDrift, v.PersistentVolumeClaim.ClaimName)
		}
		if v.ConfigMap != nil {
			if v.ConfigMap.Name != refs.ConfigMap {
				return refs, fmt.Errorf("%w: adopted deployment ConfigMap identity drift", environment.ErrSpecDrift)
			}
			configMapMatched = true
		}
	}
	if !configMapMatched {
		return refs, fmt.Errorf("%w: adopted deployment missing ConfigMap reference", environment.ErrSpecDrift)
	}
	if layoutVersion == environment.StorageLayoutV2 {
		if err := verifyBridgeDeploymentTopology(dep, liveSvc, spec.ContainerID, spec.Bridge, spec.CustomEnabled); err != nil {
			return refs, err
		}
	}
	if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
		return refs, err
	}
	if err := validatePaseoPasswordRef(dep, spec.ContainerID); err != nil {
		return refs, err
	}
	if _, err := c.ReadPaseoPassword(ctx, spec.ContainerID); err != nil {
		return refs, err
	}
	if err := c.readPaseoIdentity(ctx, spec); err != nil {
		return refs, err
	}
	if err := c.readOMPModels(ctx, spec); err != nil {
		return refs, err
	}
	return refs, nil
}

// Scale 仅支持 0 ↔ 1（0 保留对象与 PVC，只停 Pod；1 恢复）。
func (c *Client) Scale(ctx context.Context, ref environment.ObjectRefs, replicas int32) error {
	if replicas != 0 && replicas != 1 {
		return fmt.Errorf("%w: replicas=%d（仅支持 0|1，多副本调度不在本期）", environment.ErrInvalidSpec, replicas)
	}
	dep, err := c.getDeployment(ctx, ref)
	if err != nil {
		return err
	}
	var revokeErr error
	bridge := replicas == 0 && isBridgeDeployment(dep)
	if bridge {
		if err := verifyOwnership("bridge deployment", dep.Name, dep.Labels, bridgeWorkerLabels(ref)); err != nil {
			return err
		}
		revokeErr = c.withdrawBridgeTarget(ctx, ref.ContainerID)
	}
	dep.Spec.Replicas = &replicas
	if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return errors.Join(revokeErr, fmt.Errorf("scale deployment %s → %d: %w", ref.Deployment, replicas, err))
	}
	if bridge {
		return errors.Join(revokeErr, c.removeBridgeLeaf(ctx, ref))
	}
	return nil
}

// Restart 更新 Pod 模板上的 AnnotationRestartedAt 触发 Deployment 滚动重建
// （不手工删 Pod）。注解必须写在 spec.template.metadata.annotations——
// Deployment 只对 PodTemplate 变更做 rollout（PodTemplateHash 变化才建新
// ReplicaSet），对象级 metadata.annotations 变更不触发任何滚动（#111 修
// 存量写错层级：此前写 dep.Annotations 实际不会重建 Pod）。
func (c *Client) Restart(ctx context.Context, ref environment.ObjectRefs) error {
	dep, err := c.getDeployment(ctx, ref)
	if err != nil {
		return err
	}
	id := ref.ContainerID
	if id == "" {
		id = ref.Deployment
	}
	if err := validatePaseoIdentityMount(dep, id); err != nil {
		return err
	}
	if err := validatePaseoPasswordRef(dep, id); err != nil {
		return err
	}
	if _, err := c.ReadPaseoPassword(ctx, id); err != nil {
		return err
	}
	spec := environment.WorkerSpec{ContainerID: id, Framework: dep.Labels[LabelFramework], ExistingRefs: &ref}
	if err := c.readPaseoIdentity(ctx, spec); err != nil {
		return err
	}
	bridge := isBridgeDeployment(dep)
	if bridge {
		if err := verifyOwnership("bridge deployment", dep.Name, dep.Labels, bridgeWorkerLabels(ref)); err != nil {
			return err
		}
		if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
			return fmt.Errorf("bridge restart requires Recreate: %w", environment.ErrSpecDrift)
		}
		if err := c.withdrawBridgeTarget(ctx, ref.ContainerID); err != nil {
			return err
		}
	}
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	tmplAnno := dep.Spec.Template.Annotations
	tmplAnno[AnnotationRestartedAt] = restartStamp(tmplAnno[AnnotationRestartedAt])
	for i := range dep.Spec.Template.Spec.Containers {
		container := &dep.Spec.Template.Spec.Containers[i]
		if container.Name == "codex" {
			setWorkerPodUID(container)
			break
		}
	}
	if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restart deployment %s: %w", ref.Deployment, err)
	}
	if bridge {
		return c.removeBridgeLeaf(ctx, ref)
	}
	return nil
}

// DeleteWithPVCs 真删除（#117 deleting 路径）：三对象（先停 Pod）+ 三块 PVC +
// owned IPC 与 Paseo 身份 Secret，同款两阶段归属校验（任一不符全部中止）。PVC 删除带
// pvc-protection finalizer，Pod 终止后异步完成——deleting 为瞬态（ADR 0013
// 行随 purge 删除），不依赖其同步完成。
//
// 两阶段（review #82 F2）：先读取全部目标并校验归属标签（managed-by /
// container-id / worker——environment.ObjectRefs 不含 framework，以 container-id 唯一
// 锚定归属），全部通过才执行删除；归属不一致返回 environment.ErrConflict 且不删任何
// 对象（防过期/损坏引用误删陌生对象）；对象不存在保持幂等。
func (c *Client) DeleteWithPVCs(ctx context.Context, ref environment.ObjectRefs) error {
	targets := c.deleteTargetsBase(ctx, ref)
	if ref.IdentitySecret != "" {
		identityRef := ref
		identityRef.Secret = ref.IdentitySecret
		targets = append(targets, c.secretTarget(ctx, identityRef))
	}
	for _, pvc := range claimNames(&ref) {
		targets = append(targets, c.pvcTarget(ctx, ref, pvc))
	}
	if ref.Secret != "" {
		targets = append(targets, c.secretTarget(ctx, ref))
	}
	containerID := ref.ContainerID
	if containerID == "" {
		containerID = ref.Deployment
	}
	passwordRef := ref
	passwordRef.Secret = passwordSecretName(containerID)
	targets = append(targets, c.secretTarget(ctx, passwordRef))
	ompRef := ref
	ompRef.Secret = OMPModelsSecretName(containerID)
	targets = append(targets, c.secretTarget(ctx, ompRef))
	mcpRef := ref
	mcpRef.Secret = containerID + "-mcp"
	targets = append(targets, c.secretTarget(ctx, mcpRef))
	larkRef := ref
	larkRef.Secret = containerID + "-lark"
	targets = append(targets, c.secretTarget(ctx, larkRef))
	if err := c.deleteTargets(ctx, ref, targets); err != nil {
		return err
	}
	if c.bridge != nil {
		return c.deleteBridgeTarget(ctx, containerID)
	}
	return nil
}

// deleteTargetsBase Delete/DeleteWithPVCs 共用的三对象目标（顺序：先停 Pod）。
func (c *Client) deleteTargetsBase(ctx context.Context, ref environment.ObjectRefs) []deleteTarget {
	return []deleteTarget{
		{"deployment", ref.Deployment,
			func() (metav1.Object, error) {
				return c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
			},
			func() error {
				return c.clientset.AppsV1().Deployments(c.namespace).Delete(ctx, ref.Deployment, metav1.DeleteOptions{})
			}},
		{"service", ref.Service,
			func() (metav1.Object, error) {
				return c.clientset.CoreV1().Services(c.namespace).Get(ctx, ref.Service, metav1.GetOptions{})
			},
			func() error {
				return c.clientset.CoreV1().Services(c.namespace).Delete(ctx, ref.Service, metav1.DeleteOptions{})
			}},
		{"configmap", ref.ConfigMap,
			func() (metav1.Object, error) {
				return c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, ref.ConfigMap, metav1.GetOptions{})
			},
			func() error {
				return c.clientset.CoreV1().ConfigMaps(c.namespace).Delete(ctx, ref.ConfigMap, metav1.DeleteOptions{})
			}},
	}
}

func (c *Client) pvcTarget(ctx context.Context, ref environment.ObjectRefs, name string) deleteTarget {
	return deleteTarget{"pvc", name,
		func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		},
		func() error {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Delete(ctx, name, metav1.DeleteOptions{})
		}}
}

func (c *Client) secretTarget(ctx context.Context, ref environment.ObjectRefs) deleteTarget {
	return deleteTarget{"secret", ref.Secret,
		func() (metav1.Object, error) {
			return c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, ref.Secret, metav1.GetOptions{})
		},
		func() error {
			return c.clientset.CoreV1().Secrets(c.namespace).Delete(ctx, ref.Secret, metav1.DeleteOptions{})
		}}
}

type deleteTarget struct {
	what string
	name string
	get  func() (metav1.Object, error)
	del  func() error
}

// deleteTargets 两阶段执行：读取 + 归属校验全过才删（#82 F2 语义）。
func (c *Client) deleteTargets(ctx context.Context, ref environment.ObjectRefs, targets []deleteTarget) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	want := map[string]string{
		LabelManagedBy:   ManagedByValue,
		LabelContainerID: ref.Deployment,
		LabelWorker:      ref.Deployment,
	}
	if ref.ContainerID != "" {
		want[LabelContainerID] = ref.ContainerID
	}
	// 阶段一：读取 + 归属校验；不存在 = 已删除（幂等跳过）。
	var toDelete []int
	for i, t := range targets {
		obj, err := t.get()
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("get %s: %w", t.what, err)
		}
		expected := want
		if t.what == "secret" && t.name == environment.IPCSecretName(want[LabelContainerID]) {
			expected = ipcSecretLabels(want[LabelContainerID])
		}
		if t.what == "secret" && (t.name == OMPModelsSecretName(want[LabelContainerID]) || t.name == want[LabelContainerID]+"-mcp" || t.name == want[LabelContainerID]+"-lark") {
			expected = ompInstanceSecretLabels(want[LabelContainerID])
		}
		if t.what == "secret" && t.name == passwordSecretName(want[LabelContainerID]) {
			expected = map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: want[LabelContainerID]}
		}
		if err := verifyOwnership(t.what, t.name, obj.GetLabels(), expected); err != nil {
			return err
		}
		toDelete = append(toDelete, i)
	}
	// 阶段二：全部通过归属校验后才执行删除。
	for _, i := range toDelete {
		t := targets[i]
		if err := t.del(); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s: %w", t.what, err)
		}
	}
	return nil
}

// WaitReady 先读取现态，再从对应 resourceVersion 建立 Deployment/Pod watch。
// 这样不会错过 Provision 完成后已经发生的 Ready 事件；watch 断开或
// resourceVersion 过期时有限重试，最终把错误交给上层。
func (c *Client) WaitReady(ctx context.Context, ref environment.ObjectRefs) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("wait ready deployment %s: %w", ref.Deployment, environment.ErrObjectNotFound)
			}
			if ctx.Err() != nil {
				return fmt.Errorf("wait ready deployment: %w", ctx.Err())
			}
			return fmt.Errorf("get deployment for ready: %w", err)
		}
		pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{LabelWorker: ref.Deployment}.AsSelector().String()})
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("wait ready pods: %w", ctx.Err())
			}
			return fmt.Errorf("list pods for ready: %w", err)
		}
		if podsImagePullBackoff(pods.Items) {
			return environment.ErrImagePullBackoff
		}
		if deploymentReady(dep) && podsReady(pods.Items) {
			return nil
		}

		depWatch, err := c.clientset.AppsV1().Deployments(c.namespace).Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + ref.Deployment, ResourceVersion: dep.ResourceVersion})
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("wait ready deployment watch: %w", ctx.Err())
			}
			continue
		}
		podWatch, err := c.clientset.CoreV1().Pods(c.namespace).Watch(ctx, metav1.ListOptions{LabelSelector: labels.Set{LabelWorker: ref.Deployment}.AsSelector().String(), ResourceVersion: pods.ResourceVersion})
		if err != nil {
			depWatch.Stop()
			if ctx.Err() != nil {
				return fmt.Errorf("wait ready pod watch: %w", ctx.Err())
			}
			continue
		}
		ready, retry, watchErr := waitReadyEvents(ctx, dep, pods.Items, depWatch, podWatch)
		depWatch.Stop()
		podWatch.Stop()
		if ready {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("wait ready: %w", ctx.Err())
		}
		if !retry {
			return watchErr
		}
	}
	return errors.New("k8s: ready watch retry limit exceeded")
}

func podsImagePullBackoff(pods []corev1.Pod) bool {
	for i := range pods {
		for _, status := range pods[i].Status.ContainerStatuses {
			if status.State.Waiting != nil && status.State.Waiting.Reason == "ImagePullBackOff" {
				return true
			}
		}
	}
	return false
}

func deploymentReady(dep *appsv1.Deployment) bool {
	return dep != nil && dep.Status.AvailableReplicas > 0
}

func podsReady(pods []corev1.Pod) bool {
	for i := range pods {
		if podIsReady(&pods[i]) {
			return true
		}
	}
	return false
}

func waitReadyEvents(ctx context.Context, dep *appsv1.Deployment, pods []corev1.Pod, depWatch, podWatch watch.Interface) (ready, retry bool, err error) {
	for {
		if podsImagePullBackoff(pods) {
			return false, false, environment.ErrImagePullBackoff
		}
		if deploymentReady(dep) && podsReady(pods) {
			return true, false, nil
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case ev, ok := <-depWatch.ResultChan():
			if !ok {
				return false, true, errors.New("k8s: deployment ready watch closed")
			}
			if ev.Type == watch.Error {
				return false, true, fmt.Errorf("k8s: deployment ready watch error: %v", ev.Object)
			}
			if ev.Type == watch.Bookmark {
				continue
			}
			if got, ok := ev.Object.(*appsv1.Deployment); ok {
				if ev.Type == watch.Deleted {
					return false, true, errors.New("k8s: deployment deleted while waiting ready")
				}
				dep = got
			}
		case ev, ok := <-podWatch.ResultChan():
			if !ok {
				return false, true, errors.New("k8s: pod ready watch closed")
			}
			if ev.Type == watch.Error {
				return false, true, fmt.Errorf("k8s: pod ready watch error: %v", ev.Object)
			}
			if ev.Type == watch.Bookmark {
				continue
			}
			if got, ok := ev.Object.(*corev1.Pod); ok {
				found := false
				for i := range pods {
					if pods[i].Name == got.Name {
						pods[i] = *got
						found = true
						break
					}
				}
				if !found && ev.Type != watch.Deleted {
					pods = append(pods, *got)
				}
			}
		}
	}
}

// restartStamp 纳秒精度 restart 时间戳。紧凑重复调用可能撞上 wall clock
// 粒度（两次 time.Now() 同值——Windows 实测存在，Linux 低概率），此时对
// 旧值显式 +1ns，保证 annotation 严格变化、rollout 必然触发
// （review #82 F3：仅提高格式精度不足以消除同值 no-op）。
func restartStamp(prev string) string {
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	if prev != stamp {
		return stamp // 常规路径（含 prev 为空 / 旧值不同）
	}
	if ts, err := time.Parse(time.RFC3339Nano, prev); err == nil {
		return ts.Add(time.Nanosecond).Format(time.RFC3339Nano)
	}
	return stamp // 不可达兜底（stamp 恒为合法 RFC3339Nano）
}

func podIsReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (c *Client) checkRef(ref environment.ObjectRefs) error {
	if ref.Deployment == "" {
		return fmt.Errorf("%w: 引用缺少 deployment 名", environment.ErrInvalidSpec)
	}
	if ref.Namespace != "" && ref.Namespace != c.namespace {
		return fmt.Errorf("%w: ref namespace %q 与 client 绑定的 %q 不符",
			environment.ErrInvalidSpec, ref.Namespace, c.namespace)
	}
	return nil
}

func (c *Client) getDeployment(ctx context.Context, ref environment.ObjectRefs) (*appsv1.Deployment, error) {
	if err := c.checkRef(ref); err != nil {
		return nil, err
	}
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: deployment %s", environment.ErrObjectNotFound, ref.Deployment)
	}
	if err != nil {
		return nil, fmt.Errorf("get deployment %s: %w", ref.Deployment, err)
	}
	return dep, nil
}
