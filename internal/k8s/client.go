package k8s

import (
	"context"
	"errors"
	"fmt"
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

// NewClient 从集群访问参数构造 WorkerOperator。校验与 NewRESTLogReader
// 同源（parseAPIURL / token / namespace，fail-closed）。
func NewClient(apiURL, token, caFile, namespace string) (*Client, error) {
	if _, err := parseAPIURL(apiURL); err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("Kubernetes API token is required")
	}
	if namespace == "" {
		return nil, errors.New("Kubernetes namespace is required")
	}
	cfg := &rest.Config{Host: apiURL, BearerToken: token}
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

// Provision 按 ConfigMap → PVC×3 → Service → Deployment 顺序幂等创建。
// 已存在且归属一致 → 校验即成功（不 patch spec，drift 修复归 M2-b3）；
// 归属不一致 → ErrConflict；中途失败不回滚，重试从缺对象继续。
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
	if err := c.ensureObject(ctx, "deployment", bundle.Deployment.Name, bundle.Deployment.Labels,
		func(ctx context.Context) (metav1.Object, error) {
			return c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
		},
		func(ctx context.Context) error {
			_, err := c.clientset.AppsV1().Deployments(c.namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{})
			return err
		},
	); err != nil {
		return refs, fmt.Errorf("provision deployment: %w", err)
	}
	return refs, nil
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
			return fmt.Errorf("create %s: %w", what, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get %s: %w", what, err)
	}
	return verifyOwnership(what, name, obj.GetLabels(), wantLabels)
}

// verifyOwnership 校验对象携带平台统一归属标签且与期望一致；不把陌生对象
// 当成自己的（issue #81：Adopt/Provision 共用的归属判定）。
func verifyOwnership(what, name string, got, want map[string]string) error {
	for _, k := range []string{LabelManagedBy, LabelContainerID, LabelFramework, LabelWorker} {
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

// Restart 更新 AnnotationRestartedAt 触发 Deployment 滚动重建（不手工删 Pod）。
func (c *Client) Restart(ctx context.Context, ref ObjectRefs) error {
	dep, err := c.getDeployment(ctx, ref)
	if err != nil {
		return err
	}
	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[AnnotationRestartedAt] = time.Now().UTC().Format(time.RFC3339)
	if _, err := c.clientset.AppsV1().Deployments(c.namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("restart deployment %s: %w", ref.Deployment, err)
	}
	return nil
}

// Delete 删 Deployment → Service → ConfigMap（先停 Pod）；三块 PVC、Secret、
// 数据库记录与历史 session 保留。对 NotFound 幂等（视为已删除）。
func (c *Client) Delete(ctx context.Context, ref ObjectRefs) error {
	if err := c.checkRef(ref); err != nil {
		return err
	}
	deletes := []struct {
		what string
		run  func() error
	}{
		{"deployment", func() error {
			return c.clientset.AppsV1().Deployments(c.namespace).Delete(ctx, ref.Deployment, metav1.DeleteOptions{})
		}},
		{"service", func() error {
			return c.clientset.CoreV1().Services(c.namespace).Delete(ctx, ref.Service, metav1.DeleteOptions{})
		}},
		{"configmap", func() error {
			return c.clientset.CoreV1().ConfigMaps(c.namespace).Delete(ctx, ref.ConfigMap, metav1.DeleteOptions{})
		}},
	}
	for _, d := range deletes {
		if err := d.run(); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s: %w", d.what, err)
		}
	}
	return nil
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

// podIsReady 读 corev1.Pod 的 Ready 条件（与 logs.go 的私有 podReady 不同实现）。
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
