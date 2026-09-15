package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Client WorkerOperator 的 client-go 实现（issue #81）。
// 构造入参是项目自有配置值——rest.Config 不出现在装配边界，cmd/control-plane
// 从 config.Config 做字段映射即可，不需要 import client-go。
type Client struct {
	clientset kubernetes.Interface
	namespace string
}

// ClientAuth 集群访问认证：Bearer token 或 X509 客户端证书二选一
// （装配方保证互斥——config 已校验，此处防御性复核 fail-closed）。
type ClientAuth struct {
	BearerToken    string
	ClientCertFile string // X509 证书文件（PEM）；与 ClientKeyFile 成对
	ClientKeyFile  string
}

// NewClient 从集群访问参数构造 WorkerOperator。校验与 NewRESTLogReader
// 同源（parseAPIURL / namespace，fail-closed）；认证形态由 ClientAuth 提供。
func NewClient(apiURL string, auth ClientAuth, caFile, namespace string) (*Client, error) {
	if _, err := parseAPIURL(apiURL); err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	certAuth := auth.ClientCertFile != "" || auth.ClientKeyFile != ""
	if (auth.ClientCertFile != "") != (auth.ClientKeyFile != "") {
		return nil, errors.New("Kubernetes X509 客户端证书须同时提供 cert 与 key")
	}
	if certAuth && auth.BearerToken != "" {
		return nil, errors.New("Kubernetes 认证互斥：Bearer token 与 X509 客户端证书不得同时使用")
	}
	if !certAuth && auth.BearerToken == "" {
		return nil, errors.New("Kubernetes 认证缺失（Bearer token 或 X509 cert+key）")
	}
	cfg := &rest.Config{Host: apiURL}
	if certAuth {
		// 集群外控制面的临时桥接（#91：现网 kubeconfig 为 X509 客户端证书，
		// Bearer node/server token 实测 401）；SA + TokenRequest 落地后移除。
		cfg.TLSClientConfig.CertFile = auth.ClientCertFile
		cfg.TLSClientConfig.KeyFile = auth.ClientKeyFile
	} else {
		cfg.BearerToken = auth.BearerToken
	}
	if caFile != "" {
		cfg.TLSClientConfig.CAFile = caFile
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build kubernetes clientset: %w", err)
	}
	return &Client{clientset: cs, namespace: namespace}, nil
}

// newClient 注入 clientset 的内部构造（fake 测试用）。
func newClient(cs kubernetes.Interface, namespace string) (*Client, error) {
	if cs == nil {
		return nil, errors.New("k8s: nil clientset")
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	return &Client{clientset: cs, namespace: namespace}, nil
}

// Provision 按 ConfigMap → PVC×3 → Service → owned IPC Secret → Deployment
// 顺序幂等创建。已存在且归属一致 → 校验即成功（不 patch spec，drift 修复归
// M2-b3）；归属不一致 → ErrConflict；中途失败不回滚，重试从缺对象继续。
func (c *Client) Provision(ctx context.Context, spec WorkerSpec) (ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return ObjectRefs{}, fmt.Errorf("%w: spec namespace %q 与 client 绑定的 %q 不符",
			ErrInvalidSpec, spec.Namespace, c.namespace)
	}
	bundle, err := renderWorker(spec)
	if err != nil {
		return ObjectRefs{}, err
	}
	refs := bundle.refs(spec.Namespace)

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
// 不 patch）；归属不一致 → ErrConflict。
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
		return fmt.Errorf("%w: %v", ErrQuotaExceeded, err)
	}
	if strings.HasPrefix(what, "pvc ") && (errors.Is(err, ErrConflict) || apierrors.IsAlreadyExists(err)) {
		return fmt.Errorf("%w: %v", ErrPVCConflict, err)
	}
	return err
}

// verifyOwnership 校验对象携带的归属标签与期望全部一致（遍历 want 的键：
// Provision/Adopt 传完整 platformLabels 四键，Delete 传 managed-by/
// container-id/worker 三键——ObjectRefs 无 framework，container-id 已唯一
// 锚定归属）。不把陌生对象当成自己的。
func verifyOwnership(what, name string, got, want map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			return fmt.Errorf("%w: %s %q 的标签 %s=%q 与期望 %q 不符",
				ErrConflict, what, name, k, got[k], want[k])
		}
	}
	return nil
}

// Adopt 显式接管：六类对象必须全部存在（缺失 → ErrIncomplete）且归属标签
// 一致（不匹配 → ErrConflict）。纯校验，不修改任何对象。
func (c *Client) Adopt(ctx context.Context, spec WorkerSpec) (ObjectRefs, error) {
	if spec.Namespace != c.namespace {
		return ObjectRefs{}, fmt.Errorf("%w: spec namespace %q 与 client 绑定的 %q 不符",
			ErrInvalidSpec, spec.Namespace, c.namespace)
	}
	bundle, err := renderWorker(spec)
	if err != nil {
		return ObjectRefs{}, err
	}
	refs := bundle.refs(spec.Namespace)
	want := platformLabels(spec)

	targets := []struct {
		what string
		get  func() (metav1.Object, error)
	}{
		{"deployment " + bundle.Deployment.Name, func() (metav1.Object, error) {
			return c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
		}},
		{"service " + bundle.Service.Name, func() (metav1.Object, error) {
			return c.clientset.CoreV1().Services(c.namespace).Get(ctx, bundle.Service.Name, metav1.GetOptions{})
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
			return refs, fmt.Errorf("%w: 缺少 %s", ErrIncomplete, t.what)
		}
		if err != nil {
			return refs, fmt.Errorf("get %s: %w", t.what, err)
		}
		if err := verifyOwnership(t.what, obj.GetName(), obj.GetLabels(), want); err != nil {
			return refs, err
		}
	}
	return refs, nil
}

// Scale 仅支持 0 ↔ 1（0 保留对象与 PVC，只停 Pod；1 恢复）。
func (c *Client) Scale(ctx context.Context, ref ObjectRefs, replicas int32) error {
	if replicas != 0 && replicas != 1 {
		return fmt.Errorf("%w: replicas=%d（仅支持 0|1，多副本调度不在本期）", ErrInvalidSpec, replicas)
	}
	dep, err := c.getDeployment(ctx, ref)
	if err != nil {
		return err
	}
	dep.Spec.Replicas = &replicas
	if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("scale deployment %s → %d: %w", ref.Deployment, replicas, err)
	}
	return nil
}

// Restart 更新 Pod 模板上的 AnnotationRestartedAt 触发 Deployment 滚动重建
// （不手工删 Pod）。注解必须写在 spec.template.metadata.annotations——
// Deployment 只对 PodTemplate 变更做 rollout（PodTemplateHash 变化才建新
// ReplicaSet），对象级 metadata.annotations 变更不触发任何滚动（#111 修
// 存量写错层级：此前写 dep.Annotations 实际不会重建 Pod）。
func (c *Client) Restart(ctx context.Context, ref ObjectRefs) error {
	dep, err := c.getDeployment(ctx, ref)
	if err != nil {
		return err
	}
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	tmplAnno := dep.Spec.Template.Annotations
	tmplAnno[AnnotationRestartedAt] = restartStamp(tmplAnno[AnnotationRestartedAt])
	if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restart deployment %s: %w", ref.Deployment, err)
	}
	return nil
}

// Delete 删 Deployment → Service → ConfigMap（先停 Pod）；三块 PVC、Secret、
// 数据库记录与历史 session 保留。
//
// 两阶段（review #82 F2）：先读取全部目标并校验归属标签（managed-by /
// container-id / worker——ObjectRefs 不含 framework，以 container-id 唯一
// 锚定归属），全部通过才执行删除；归属不一致返回 ErrConflict 且不删任何
// 对象（防过期/损坏引用误删陌生对象）；对象不存在保持幂等。
func (c *Client) Delete(ctx context.Context, ref ObjectRefs) error {
	return c.deleteTargets(ctx, ref, c.deleteTargetsBase(ctx, ref))
}

// DeleteWithPVCs 真删除（#117 deleting 路径）：Delete 的三对象 + 三块 PVC +
// owned IPC Secret，同款两阶段归属校验（任一不符全部中止）。PVC 删除带
// pvc-protection finalizer，Pod 终止后异步完成——终态语义（deleting 墓碑）
// 不依赖其同步完成。
func (c *Client) DeleteWithPVCs(ctx context.Context, ref ObjectRefs) error {
	targets := c.deleteTargetsBase(ctx, ref)
	for _, pvc := range ref.PVCs {
		targets = append(targets, c.pvcTarget(ctx, ref, pvc))
	}
	if ref.Secret != "" {
		targets = append(targets, c.secretTarget(ctx, ref))
	}
	return c.deleteTargets(ctx, ref, targets)
}

// deleteTargetsBase Delete/DeleteWithPVCs 共用的三对象目标（顺序：先停 Pod）。
func (c *Client) deleteTargetsBase(ctx context.Context, ref ObjectRefs) []deleteTarget {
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

func (c *Client) pvcTarget(ctx context.Context, ref ObjectRefs, name string) deleteTarget {
	return deleteTarget{"pvc", name,
		func() (metav1.Object, error) {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
		},
		func() error {
			return c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Delete(ctx, name, metav1.DeleteOptions{})
		}}
}

func (c *Client) secretTarget(ctx context.Context, ref ObjectRefs) deleteTarget {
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
func (c *Client) deleteTargets(ctx context.Context, ref ObjectRefs, targets []deleteTarget) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	want := map[string]string{
		LabelManagedBy:   ManagedByValue,
		LabelContainerID: ref.Deployment,
		LabelWorker:      ref.Deployment,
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
		if err := verifyOwnership(t.what, t.name, obj.GetLabels(), want); err != nil {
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
func (c *Client) WaitReady(ctx context.Context, ref ObjectRefs) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("wait ready deployment %s: %w", ref.Deployment, ErrObjectNotFound)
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
			return ErrImagePullBackoff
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
			return false, false, ErrImagePullBackoff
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

// Observe 监听 Deployment（fieldSelector 按名）与 worker Pod（labelSelector
// worker=<deployment>，与日志读取同键）双流合流，转成 Observation。context
// 取消正常返回 nil；任一 watch 流关闭即显式返回错误，不静默吞掉。
func (c *Client) Observe(ctx context.Context, ref ObjectRefs, onEvent func(Observation)) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	depWatch, err := c.clientset.AppsV1().Deployments(c.namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector: "metadata.name=" + ref.Deployment,
	})
	if err != nil {
		return fmt.Errorf("watch deployments: %w", err)
	}
	defer depWatch.Stop()
	podWatch, err := c.clientset.CoreV1().Pods(c.namespace).Watch(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{LabelWorker: ref.Deployment}.AsSelector().String(),
	})
	if err != nil {
		return fmt.Errorf("watch pods: %w", err)
	}
	defer podWatch.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-depWatch.ResultChan():
			if !ok {
				return errors.New("k8s: deployment watch 流意外关闭")
			}
			if ev.Type == watch.Error {
				// watch.Error 事件携带 *metav1.Status（resourceVersion 过期等），
				// 静默跳过会让上层永久失明——显式返回（review #82 F1）。
				return fmt.Errorf("k8s: deployment watch 错误事件: %v", ev.Object)
			}
			if ev.Type == watch.Bookmark {
				continue
			}
			dep, valid := ev.Object.(*appsv1.Deployment)
			if !valid {
				continue
			}
			obs := Observation{Deployment: dep.Name}
			if ev.Type == watch.Deleted {
				obs.Deleted = true
			} else {
				if dep.Spec.Replicas != nil {
					obs.Replicas = *dep.Spec.Replicas
				}
				obs.Available = dep.Status.AvailableReplicas
			}
			onEvent(obs)
		case ev, ok := <-podWatch.ResultChan():
			if !ok {
				return errors.New("k8s: pod watch 流意外关闭")
			}
			if ev.Type == watch.Error {
				return fmt.Errorf("k8s: pod watch 错误事件: %v", ev.Object)
			}
			if ev.Type == watch.Bookmark {
				continue
			}
			pod, valid := ev.Object.(*corev1.Pod)
			if !valid {
				continue
			}
			obs := Observation{Deployment: ref.Deployment, PodName: pod.Name, Phase: string(pod.Status.Phase)}
			if ev.Type == watch.Deleted {
				obs.Deleted = true
			} else {
				obs.Ready = podIsReady(pod)
			}
			onEvent(obs)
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

func (c *Client) checkRef(ref ObjectRefs) error {
	if ref.Deployment == "" {
		return fmt.Errorf("%w: 引用缺少 deployment 名", ErrInvalidSpec)
	}
	if ref.Namespace != "" && ref.Namespace != c.namespace {
		return fmt.Errorf("%w: ref namespace %q 与 client 绑定的 %q 不符",
			ErrInvalidSpec, ref.Namespace, c.namespace)
	}
	return nil
}

func (c *Client) getDeployment(ctx context.Context, ref ObjectRefs) (*appsv1.Deployment, error) {
	if err := c.checkRef(ref); err != nil {
		return nil, err
	}
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, ref.Deployment, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: deployment %s", ErrObjectNotFound, ref.Deployment)
	}
	if err != nil {
		return nil, fmt.Errorf("get deployment %s: %w", ref.Deployment, err)
	}
	return dep, nil
}
