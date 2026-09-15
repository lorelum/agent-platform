package k8s

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func newFakeOperator(t *testing.T) (*Client, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset()
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	return c, cs
}

func int32Ptr(v int32) *int32 { return &v }

// TestProvisionCreatesAllObjects 首次创建全对象 + refs + 归属标签。
func TestProvisionCreatesAllObjects(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()

	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if refs.Deployment != "ctr-golden" || refs.Service != "ctr-golden" ||
		refs.ConfigMap != "ctr-golden-config" || refs.Namespace != "agents" ||
		len(refs.PVCs) != 3 || refs.PVCs[0] != "ctr-golden-workspace" {
		t.Fatalf("refs 不符: %+v", refs)
	}
	if _, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err != nil {
		t.Errorf("Deployment 未创建: %v", err)
	}
	if _, err := cs.CoreV1().Services("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err != nil {
		t.Errorf("Service 未创建: %v", err)
	}
	if _, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{}); err != nil {
		t.Errorf("ConfigMap 未创建: %v", err)
	}
	for _, name := range []string{"ctr-golden-workspace", "ctr-golden-codex", "ctr-golden-paseo"} {
		if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, name, metav1.GetOptions{}); err != nil {
			t.Errorf("PVC %s 未创建: %v", name, err)
		}
	}
	// 渲染产物内容进集群：ConfigMap 四键 + Secret 引用形态。
	cm, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get cm: %v", err)
	}
	if len(cm.Data) != 4 || cm.Data[CMKeyDesiredConfigJSON] != `{"revision":1}` {
		t.Errorf("ConfigMap data 不符: %+v", cm.Data)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep: %v", err)
	}
	env := dep.Spec.Template.Spec.Containers[0].Env
	if len(env) != 3 || env[0].Name != "IPC_TOKEN_FILE" ||
		env[1].ValueFrom == nil || env[1].ValueFrom.SecretKeyRef == nil {
		t.Errorf("env Secret 引用形态不符: %+v", env)
	}
	// owned ipc Secret 随 Provision 创建（先于 Deployment 卷引用）。
	if refs.Secret != "ctr-golden-ipc" {
		t.Errorf("refs.Secret = %q，应为 ctr-golden-ipc", refs.Secret)
	}
	sec, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-golden-ipc", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("ipc secret 未随 Provision 创建: %v", err)
	}
	if len(sec.Data[IPCSecretKey]) == 0 {
		t.Errorf("ipc secret 缺少 token 键")
	}
	for k, v := range ipcSecretLabels("ctr-golden") {
		if sec.Labels[k] != v {
			t.Errorf("ipc secret 标签 %s=%q，应为 %q", k, sec.Labels[k], v)
		}
	}
}

// TestProvisionIdempotent 重复执行：归属一致即成功，不重复创建、不 patch。
func TestProvisionIdempotent(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()

	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("首次 Provision: %v", err)
	}
	// 篡改 Deployment spec（模拟 drift）——重复 Provision 不得 patch 回去（归 M2-b3）。
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep: %v", err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "drifted:tag"
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("注入 drift: %v", err)
	}

	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("重复 Provision 应幂等成功: %v", err)
	}
	pvcs, err := cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pvcs: %v", err)
	}
	if len(pvcs.Items) != 3 {
		t.Errorf("重复 Provision 后 PVC 数量 = %d（应仍为 3，无重复创建）", len(pvcs.Items))
	}
	dep2, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get dep2: %v", err)
	}
	if dep2.Spec.Template.Spec.Containers[0].Image != "drifted:tag" {
		t.Errorf("重复 Provision patch 了 spec（只应校验归属，drift 修复归 M2-b3）")
	}
}

// TestProvisionConflictOnForeignObject 同名但归属不一致 → ErrConflict，不接管陌生对象。
func TestProvisionConflictOnForeignObject(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	// 预置一个 container-id 不同的同名 Deployment。
	foreign := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      "ctr-golden",
		Namespace: "agents",
		Labels:    map[string]string{LabelContainerID: "someone-else", LabelWorker: "ctr-golden"},
	}}
	if _, err := cs.AppsV1().Deployments("agents").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed foreign deployment: %v", err)
	}
	_, err := c.Provision(ctx, testSpec())
	if err == nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("期望 ErrConflict，实际 %v", err)
	}
}

// TestProvisionNamespaceMismatch spec namespace 与 client 绑定不符 → ErrInvalidSpec。
func TestProvisionNamespaceMismatch(t *testing.T) {
	c, _ := newFakeOperator(t)
	spec := testSpec()
	spec.Namespace = "other-ns"
	if _, err := c.Provision(context.Background(), spec); err == nil || !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("期望 ErrInvalidSpec，实际 %v", err)
	}
}

// TestProvisionPartialFailureConverges 中途失败不回滚：ConfigMap/PVC/Service
// 已建、Deployment 失败；重试后收敛补齐。
func TestProvisionPartialFailureConverges(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	failDeployment := true
	cs.PrependReactor("create", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failDeployment {
			return true, nil, errors.New("injected create failure")
		}
		return false, nil, nil
	})

	if _, err := c.Provision(ctx, testSpec()); err == nil || !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("期望 Deployment 创建失败，实际 %v", err)
	}
	// 部分创建保留（不回滚）。
	if _, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{}); err != nil {
		t.Errorf("中途失败后 ConfigMap 应保留: %v", err)
	}
	pvcs, _ := cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, metav1.ListOptions{})
	if len(pvcs.Items) != 3 {
		t.Errorf("中途失败后 PVC 应保留 3 块，实际 %d", len(pvcs.Items))
	}

	failDeployment = false
	if _, err := c.Provision(ctx, testSpec()); err != nil {
		t.Fatalf("重试应收敛: %v", err)
	}
	if _, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err != nil {
		t.Errorf("收敛后 Deployment 应存在: %v", err)
	}
}

// TestAdoptTakesOverMatchingSet 归属一致的完整集合可接管。
func TestAdoptTakesOverMatchingSet(t *testing.T) {
	c, _ := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	// 用 Provision 建出归属一致的全套，再 Adopt 校验。
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("seed via Provision: %v", err)
	}
	refs, err := c.Adopt(ctx, spec)
	if err != nil {
		t.Fatalf("Adopt 应成功: %v", err)
	}
	if refs.Deployment != "ctr-golden" || len(refs.PVCs) != 3 {
		t.Errorf("Adopt refs 不符: %+v", refs)
	}
}

// TestAdoptRejectsIncomplete 缺对象 → ErrIncomplete，不半接管。
func TestAdoptRejectsIncomplete(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	// 只建 Deployment，其余缺失。
	dep, err := renderDeployment(spec)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if _, err := cs.AppsV1().Deployments("agents").Create(ctx, &dep, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed deployment: %v", err)
	}
	if _, err := c.Adopt(ctx, spec); err == nil || !errors.Is(err, ErrIncomplete) {
		t.Fatalf("期望 ErrIncomplete，实际 %v", err)
	}
}

// TestAdoptRejectsForeignLabels 归属标签不一致 → ErrConflict。
func TestAdoptRejectsForeignLabels(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	// 六对象齐全但 container-id 标签是别人的。
	foreignLabels := map[string]string{
		LabelManagedBy: ManagedByValue, LabelContainerID: "someone-else",
		LabelFramework: "codex", LabelWorker: "ctr-golden",
	}
	dep, _ := renderDeployment(spec)
	dep.Labels = foreignLabels
	dep.Spec.Template.Labels = map[string]string{LabelWorker: "ctr-golden"}
	if _, err := cs.AppsV1().Deployments("agents").Create(ctx, &dep, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc, _ := renderService(spec)
	svc.Labels = foreignLabels
	if _, err := cs.CoreV1().Services("agents").Create(ctx, &svc, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed svc: %v", err)
	}
	cm, _ := renderConfigMap(spec)
	cm.Labels = foreignLabels
	if _, err := cs.CoreV1().ConfigMaps("agents").Create(ctx, &cm, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed cm: %v", err)
	}
	pvcs, _ := renderPVCs(spec)
	for i := range pvcs {
		pvcs[i].Labels = foreignLabels
		if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Create(ctx, &pvcs[i], metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed pvc: %v", err)
		}
	}
	if _, err := c.Adopt(ctx, spec); err == nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("期望 ErrConflict，实际 %v", err)
	}
}

// TestScaleOnlyZeroOrOne 2 → ErrInvalidSpec；0 停 Pod 保对象；1 恢复。
func TestScaleOnlyZeroOrOne(t *testing.T) {
	c, _ := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := c.Scale(ctx, refs, 2); err == nil || !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("replicas=2 期望 ErrInvalidSpec，实际 %v", err)
	}
	if err := c.Scale(ctx, refs, -1); err == nil || !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("replicas=-1 期望 ErrInvalidSpec，实际 %v", err)
	}
	if err := c.Scale(ctx, refs, 0); err != nil {
		t.Fatalf("Scale 0: %v", err)
	}
	dep, err := c.getDeployment(ctx, refs)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Errorf("Scale 0 后 replicas = %v", dep.Spec.Replicas)
	}
	// 对象仍在（0 = 停 Pod，不删对象）。
	if _, err := c.getDeployment(ctx, refs); err != nil {
		t.Errorf("Scale 0 不应删除 Deployment: %v", err)
	}
	if err := c.Scale(ctx, refs, 1); err != nil {
		t.Fatalf("Scale 1: %v", err)
	}
	dep, _ = c.getDeployment(ctx, refs)
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Errorf("Scale 1 后 replicas = %v", dep.Spec.Replicas)
	}
}

// TestScaleMissingDeployment 目标不存在 → ErrObjectNotFound。
func TestScaleMissingDeployment(t *testing.T) {
	c, _ := newFakeOperator(t)
	err := c.Scale(context.Background(), ObjectRefs{Namespace: "agents", Deployment: "nope"}, 1)
	if err == nil || !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("期望 ErrObjectNotFound，实际 %v", err)
	}
}

// TestRestartUpdatesAnnotation 通过 Pod 模板 annotation 触发（spec.template
// 变更才 rollout——对象级注解变更不触发，#111 修存量写错层级），不动 Pod。
func TestRestartUpdatesAnnotation(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	before := time.Now().UTC().Add(-time.Minute)
	if err := c.Restart(ctx, refs); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	stamp := dep.Spec.Template.Annotations[AnnotationRestartedAt]
	if stamp == "" {
		t.Fatalf("Pod 模板缺少 %s annotation（须写在 spec.template 才触发 rollout）", AnnotationRestartedAt)
	}
	if _, exists := dep.Annotations[AnnotationRestartedAt]; exists {
		t.Errorf("restarted-at 应只写 Pod 模板，对象级也出现: %v", dep.Annotations)
	}
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatalf("annotation 不是 RFC3339: %q", stamp)
	}
	if ts.Before(before) {
		t.Errorf("restart 时间戳 %v 早于调用前 %v", ts, before)
	}
}

// TestDeleteKeepsPVCs 删工作对象、保三块 PVC；幂等。
func TestDeleteKeepsPVCs(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := c.Delete(ctx, refs); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err == nil {
		t.Errorf("Deployment 应被删除")
	}
	if _, err := cs.CoreV1().Services("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err == nil {
		t.Errorf("Service 应被删除")
	}
	if _, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{}); err == nil {
		t.Errorf("ConfigMap 应被删除")
	}
	pvcs, err := cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pvcs: %v", err)
	}
	if len(pvcs.Items) != 3 {
		t.Errorf("PVC 应保留 3 块，实际 %d", len(pvcs.Items))
	}
	// 幂等：对已删除集合重复 Delete 成功。
	if err := c.Delete(ctx, refs); err != nil {
		t.Fatalf("重复 Delete 应幂等: %v", err)
	}
}

// TestObserveWatchErrorEvent watch.Error 事件（携带 *metav1.Status，如
// resourceVersion 过期）必须显式返回错误，不得静默吞掉（review #82 F1）。
func TestObserveWatchErrorEvent(t *testing.T) {
	for _, stream := range []string{"deployment", "pod"} {
		h := newObserveHarness(t, "ctr-golden")
		ctx, cancel := context.WithCancel(context.Background())
		h.start(ctx, "ctr-golden")

		status := &metav1.Status{Status: "Failure", Reason: "Gone", Message: "too old resource version"}
		if stream == "deployment" {
			h.depW.Error(status)
		} else {
			h.podW.Error(status)
		}
		select {
		case err := <-h.done:
			if err == nil {
				t.Errorf("[%s] watch.Error 事件应返回错误，实际 nil", stream)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("[%s] Observe 未随 watch.Error 退出", stream)
		}
		cancel()
	}
}

// TestDeleteRejectsForeignObjects 删除前归属校验：任一目标对象归属不一致
// → ErrConflict 且不删任何对象（原子，review #82 F2）。
func TestDeleteRejectsForeignObjects(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	// 篡改 Service 的归属标签，模拟过期/被改写的对象。
	svc, err := cs.CoreV1().Services("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get svc: %v", err)
	}
	svc.Labels[LabelContainerID] = "someone-else"
	if _, err := cs.CoreV1().Services("agents").Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("篡改 labels: %v", err)
	}

	if err := c.Delete(ctx, refs); err == nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("期望 ErrConflict，实际 %v", err)
	}
	// 原子性：归属校验失败的删除不得移除任何对象。
	for what, err := range map[string]error{
		"deployment": func() error {
			_, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
			return err
		}(),
		"service": func() error {
			_, err := cs.CoreV1().Services("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
			return err
		}(),
		"configmap": func() error {
			_, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{})
			return err
		}(),
	} {
		if err != nil {
			t.Errorf("冲突删除后 %s 不应被删除: %v", what, err)
		}
	}
}

// TestRestartTwiceSameSecond 连续两次 Restart 产生不同的 annotation 值
// （纳秒精度，同秒重试也触发 rollout，review #82 F3）。
func TestRestartTwiceSameSecond(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	stamp := func() string {
		t.Helper()
		if err := c.Restart(ctx, refs); err != nil {
			t.Fatalf("Restart: %v", err)
		}
		dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		return dep.Spec.Template.Annotations[AnnotationRestartedAt]
	}
	first, second := stamp(), stamp()
	if first == second {
		t.Errorf("连续两次 Restart 的 annotation 相同（%q），第二次将是静默 no-op", first)
	}
	if _, err := time.Parse(time.RFC3339Nano, second); err != nil {
		t.Errorf("annotation 不是 RFC3339(Nano): %q", second)
	}
}

// observeHarness 注入可控 fake watcher 的 operator + 事件收集。
type observeHarness struct {
	client *Client
	depW   *watch.FakeWatcher
	podW   *watch.FakeWatcher
	events chan Observation
	done   chan error
}

func newObserveHarness(t *testing.T, deployment string) *observeHarness {
	t.Helper()
	cs := fake.NewSimpleClientset()
	depW := watch.NewFake()
	podW := watch.NewFake()
	cs.PrependWatchReactor("deployments", k8stesting.DefaultWatchReactor(depW, nil))
	cs.PrependWatchReactor("pods", k8stesting.DefaultWatchReactor(podW, nil))
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	return &observeHarness{
		client: c, depW: depW, podW: podW,
		events: make(chan Observation, 16),
		done:   make(chan error, 1),
	}
}

func (h *observeHarness) start(ctx context.Context, deployment string) {
	go func() {
		h.done <- h.client.Observe(ctx, ObjectRefs{Namespace: "agents", Deployment: deployment}, func(o Observation) {
			h.events <- o
		})
	}()
}

func (h *observeHarness) waitForEvent(t *testing.T) Observation {
	t.Helper()
	select {
	case o := <-h.events:
		return o
	case <-time.After(5 * time.Second):
		t.Fatalf("等待 observation 超时")
		return Observation{}
	}
}

// TestObserveDeploymentAndPodEvents watch 事件 → Observation 转换
// （Added/Modified/Deleted；Deployment 填副本数、Pod 填 phase/ready）。
func TestObserveDeploymentAndPodEvents(t *testing.T) {
	h := newObserveHarness(t, "ctr-golden")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.start(ctx, "ctr-golden")

	h.depW.Add(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-golden", Namespace: "agents"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(1)},
		Status:     appsv1.DeploymentStatus{AvailableReplicas: 1},
	})
	o := h.waitForEvent(t)
	if o.Deployment != "ctr-golden" || o.Replicas != 1 || o.Available != 1 || o.Deleted {
		t.Errorf("Deployment Added 事件转换不符: %+v", o)
	}

	h.depW.Modify(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-golden", Namespace: "agents"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(0)},
	})
	o = h.waitForEvent(t)
	if o.Replicas != 0 || o.Deleted {
		t.Errorf("Deployment Modified 事件转换不符: %+v", o)
	}

	h.depW.Delete(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-golden", Namespace: "agents"},
	})
	o = h.waitForEvent(t)
	if !o.Deleted {
		t.Errorf("Deployment Deleted 事件应置 Deleted: %+v", o)
	}

	h.podW.Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-golden-abc", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-golden"}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
		}},
	})
	o = h.waitForEvent(t)
	if o.PodName != "ctr-golden-abc" || o.Phase != "Running" || !o.Ready || o.Deleted {
		t.Errorf("Pod Added 事件转换不符: %+v", o)
	}

	h.podW.Delete(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-golden-abc", Namespace: "agents"},
	})
	o = h.waitForEvent(t)
	if o.PodName != "ctr-golden-abc" || !o.Deleted {
		t.Errorf("Pod Deleted 事件转换不符: %+v", o)
	}

	// context 取消：正常退出（返回 nil）。
	cancel()
	select {
	case err := <-h.done:
		if err != nil {
			t.Errorf("context 取消应返回 nil，实际 %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Observe 未随 context 取消退出")
	}
}

// TestObserveWatchClosed watch 流意外关闭 → 显式返回错误，不静默吞掉。
func TestObserveWatchClosed(t *testing.T) {
	h := newObserveHarness(t, "ctr-golden")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.start(ctx, "ctr-golden")

	h.depW.Stop()
	select {
	case err := <-h.done:
		if err == nil {
			t.Errorf("watch 流关闭应返回错误，实际 nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Observe 未随 watch 关闭退出")
	}
}

// TestObserveInvalidRef 引用非法 → ErrInvalidSpec。
func TestObserveInvalidRef(t *testing.T) {
	c, _ := newFakeOperator(t)
	err := c.Observe(context.Background(), ObjectRefs{Namespace: "agents"}, func(Observation) {})
	if err == nil || !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("期望 ErrInvalidSpec，实际 %v", err)
	}
	err = c.Observe(context.Background(), ObjectRefs{Deployment: "x", Namespace: "other"}, func(Observation) {})
	if err == nil || !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("跨 namespace ref 期望 ErrInvalidSpec，实际 %v", err)
	}
}

// 测试用自签证书（CN=test-ca / test-client，一次性生成嵌入——client-go 会
// 真实解析 PEM，空内容/伪内容过不了 NewForConfig）。
const (
	testCAPEM = `-----BEGIN CERTIFICATE-----
MIIBVTCB+6ADAgECAgEBMAoGCCqGSM49BAMCMBIxEDAOBgNVBAMTB3Rlc3QtY2Ew
HhcNMjYwOTEzMTExOTI5WhcNMjYwOTE0MTIxOTI5WjASMRAwDgYDVQQDEwd0ZXN0
LWNhMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAExja0c0oEh7XfLO80AxGAp9F+
YOJUZjcgB26B+PF9lFCLrRnVPEXw5t1ObRdz5RPb87hLRSquelKVsI4ETBpQ1aNC
MEAwDgYDVR0PAQH/BAQDAgKEMA8GA1UdEwEB/wQFMAMBAf8wHQYDVR0OBBYEFD83
k8wvtcBJtj7LicDZnBcWPinNMAoGCCqGSM49BAMCA0kAMEYCIQD7Amy2qxXWRb1y
QiOT/QhiYrl4NqDVR0oLg9Madb4iagIhAMdrJKDd5WS5aThzFED0ijvp2roNFwqn
zyy0y8Gp4tf8
-----END CERTIFICATE-----
`
	testCertPEM = `-----BEGIN CERTIFICATE-----
MIIBXjCCAQOgAwIBAgIBATAKBggqhkjOPQQDAjAWMRQwEgYDVQQDEwt0ZXN0LWNs
aWVudDAeFw0yNjA5MTMxMTE5MjlaFw0yNjA5MTQxMjE5MjlaMBYxFDASBgNVBAMT
C3Rlc3QtY2xpZW50MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEg5/JIvdHEfWh
R/a6RiwZZwdg9l9r5xZ7C6PgfE+uL5FbkxreR55esYorYNp4g+P0UkhlA/PkfQlt
yoHG89g9P6NCMEAwDgYDVR0PAQH/BAQDAgKEMA8GA1UdEwEB/wQFMAMBAf8wHQYD
VR0OBBYEFGF9yE8Xl3aqrbMJ4r6KLpAmgW4+MAoGCCqGSM49BAMCA0kAMEYCIQDR
ZQSl01AneUzV1vzaUE3BZXsVEq8MDkO2ZAxirAI9IAIhAKL/BaoO3KeyKK6kaf9Q
zOfh4cWkOvT8QrjGG+LSa5tt
-----END CERTIFICATE-----
`
	testKeyPEM = `-----BEGIN EC PRIVATE KEY-----
MHcCAQEEIBY4rlFy7ugVpIfmUZDSgCvd3DON93j8FX0BR3GJfDxvoAoGCCqGSM49
AwEHoUQDQgAEg5/JIvdHEfWhR/a6RiwZZwdg9l9r5xZ7C6PgfE+uL5FbkxreR55e
sYorYNp4g+P0UkhlA/PkfQltyoHG89g9Pw==
-----END EC PRIVATE KEY-----
`
)

// TestNewClientValidations 构造参数 fail-closed（对齐 NewRESTLogReader）。
func TestNewClientValidations(t *testing.T) {
	bearer := ClientAuth{BearerToken: "tok"}
	if _, err := NewClient("", bearer, "", "agents"); err == nil {
		t.Errorf("空 apiURL 应报错")
	}
	if _, err := NewClient("http://10.0.0.1:6443/prefix", bearer, "", "agents"); err == nil {
		t.Errorf("带 path 的 apiURL 应报错")
	}
	if _, err := NewClient("http://10.0.0.1:6443", ClientAuth{}, "", "agents"); err == nil {
		t.Errorf("认证缺失应报错")
	}
	if _, err := NewClient("http://10.0.0.1:6443", bearer, "", ""); err == nil {
		t.Errorf("空 namespace 应报错")
	}
	if _, err := NewClient("http://10.0.0.1:6443", bearer, "", "agents"); err != nil {
		t.Errorf("合法参数不应报错: %v", err)
	}
	// X509（#91）：cert/key 半配置、与 Bearer 并列均 fail-closed；完整套合法。
	cert := ClientAuth{ClientCertFile: "client.crt"}
	if _, err := NewClient("http://10.0.0.1:6443", cert, "", "agents"); err == nil {
		t.Errorf("cert 无 key 应报错")
	}
	both := ClientAuth{BearerToken: "tok", ClientCertFile: "c.crt", ClientKeyFile: "c.key"}
	if _, err := NewClient("http://10.0.0.1:6443", both, "", "agents"); err == nil {
		t.Errorf("Bearer 与 X509 并列应报错")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{"client.crt": testCertPEM, "client.key": testKeyPEM, "ca.crt": testCAPEM} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	full := ClientAuth{ClientCertFile: filepath.Join(dir, "client.crt"), ClientKeyFile: filepath.Join(dir, "client.key")}
	if _, err := NewClient("https://10.0.0.1:6443", full, filepath.Join(dir, "ca.crt"), "agents"); err != nil {
		t.Errorf("完整 X509 参数不应报错: %v", err)
	}
}

func TestWaitReadyUsesCurrentStateAndWatch(t *testing.T) {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ctr-ready", Namespace: "agents"}, Status: appsv1.DeploymentStatus{AvailableReplicas: 0}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ctr-ready-pod", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-ready"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	cs := fake.NewSimpleClientset(dep, pod)
	depWatch := watch.NewFake()
	podWatch := watch.NewFake()
	cs.PrependWatchReactor("deployments", func(k8stesting.Action) (bool, watch.Interface, error) { return true, depWatch, nil })
	cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) { return true, podWatch, nil })
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		time.Sleep(10 * time.Millisecond)
		dep.Status.AvailableReplicas = 1
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		depWatch.Modify(dep)
		podWatch.Modify(pod)
	}()
	if err := c.WaitReady(ctx, ObjectRefs{Namespace: "agents", Deployment: "ctr-ready"}); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
}

func TestWaitReadyReturnsImmediatelyForReadyCurrentState(t *testing.T) {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ctr-ready", Namespace: "agents"}, Status: appsv1.DeploymentStatus{AvailableReplicas: 1}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ctr-ready-pod", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-ready"}}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	cs := fake.NewSimpleClientset(dep, pod)
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.WaitReady(ctx, ObjectRefs{Namespace: "agents", Deployment: "ctr-ready"}); err != nil {
		t.Fatalf("WaitReady current state: %v", err)
	}
}

func TestWaitReadyRetriesGone(t *testing.T) {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ctr-gone", Namespace: "agents"}, Status: appsv1.DeploymentStatus{AvailableReplicas: 0}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ctr-gone-pod", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-gone"}}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	cs := fake.NewSimpleClientset(dep, pod)
	depWatch := watch.NewFake()
	podWatch := watch.NewFake()
	watchesReady := make(chan struct{})
	cs.PrependWatchReactor("deployments", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, depWatch, nil
	})
	cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
		select {
		case <-watchesReady:
		default:
			close(watchesReady)
		}
		return true, podWatch, nil
	})
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-watchesReady
		dep.Status.AvailableReplicas = 1
		if _, err := cs.AppsV1().Deployments("agents").Update(context.Background(), dep, metav1.UpdateOptions{}); err != nil {
			return
		}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		_, _ = cs.CoreV1().Pods("agents").Update(context.Background(), pod, metav1.UpdateOptions{})
		depWatch.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonGone, Code: 410})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.WaitReady(ctx, ObjectRefs{Namespace: "agents", Deployment: "ctr-gone"}); err != nil {
		t.Fatalf("WaitReady should retry 410 Gone: %v", err)
	}
}

func TestWaitReadyReturnsContextTimeout(t *testing.T) {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ctr-timeout", Namespace: "agents"}, Status: appsv1.DeploymentStatus{AvailableReplicas: 0}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ctr-timeout-pod", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-timeout"}}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	cs := fake.NewSimpleClientset(dep, pod)
	cs.PrependWatchReactor("deployments", func(k8stesting.Action) (bool, watch.Interface, error) { return true, watch.NewFake(), nil })
	cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) { return true, watch.NewFake(), nil })
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = c.WaitReady(ctx, ObjectRefs{Namespace: "agents", Deployment: "ctr-timeout"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitReady timeout error = %v, want context.DeadlineExceeded", err)
	}
}

func TestReconcileRepairsMutableFields(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "registry.invalid/old:tag"
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cm, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, spec.ContainerID+"-config", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cm.Data[CMKeyDesiredConfigJSON] = `{"stale":true}`
	if _, err := cs.CoreV1().ConfigMaps("agents").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	result, err := c.Reconcile(ctx, spec)
	if err != nil || !result.Changed {
		t.Fatalf("reconcile result=%+v err=%v", result, err)
	}
	dep, _ = cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if dep.Spec.Template.Spec.Containers[0].Image != spec.Image.Repository+"@"+spec.Image.Digest {
		t.Fatalf("image=%q was not repaired", dep.Spec.Template.Spec.Containers[0].Image)
	}
	cm, _ = cs.CoreV1().ConfigMaps("agents").Get(ctx, spec.ContainerID+"-config", metav1.GetOptions{})
	if cm.Data[CMKeyDesiredConfigJSON] != spec.Config.DesiredConfigJSON {
		t.Fatalf("desired config=%q was not repaired", cm.Data[CMKeyDesiredConfigJSON])
	}
}

func TestReconcileRejectsDeploymentSelectorDrift(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Selector.MatchLabels[LabelWorker] = "other-worker"
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(ctx, spec); err == nil || !errors.Is(err, ErrSpecDrift) {
		t.Fatalf("selector drift err=%v, want ErrSpecDrift", err)
	}
}

func TestListManagedAndMarkOrphanIsIdempotent(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := cs.AppsV1().Deployments("agents").Delete(ctx, spec.ContainerID, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	refs, err := c.ListManaged(ctx)
	if err != nil || len(refs) != 1 {
		t.Fatalf("managed refs=%+v err=%v", refs, err)
	}
	if refs[0].ContainerID != spec.ContainerID || refs[0].ConfigMap == "" || len(refs[0].PVCs) != 3 {
		t.Fatalf("managed refs=%+v", refs[0])
	}
	if changed, err := c.MarkOrphan(ctx, refs[0]); err != nil || !changed {
		t.Fatalf("first orphan mark changed=%v err=%v", changed, err)
	}
	if changed, err := c.MarkOrphan(ctx, refs[0]); err != nil || changed {
		t.Fatalf("second orphan mark changed=%v err=%v", changed, err)
	}
	cm, _ := cs.CoreV1().ConfigMaps("agents").Get(ctx, refs[0].ConfigMap, metav1.GetOptions{})
	if cm.Labels[LabelOrphan] != "true" {
		t.Fatalf("orphan label=%q", cm.Labels[LabelOrphan])
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, refs[0].PVCs[0], metav1.GetOptions{}); err != nil {
		t.Fatalf("orphan PVC should remain: %v", err)
	}
}

func TestWaitReadyReturnsImagePullBackoff(t *testing.T) {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "ctr-pull", Namespace: "agents"}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-pull-pod", Namespace: "agents", Labels: map[string]string{LabelWorker: "ctr-pull"}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}},
	}
	cs := fake.NewSimpleClientset(dep, pod)
	c, err := newClient(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	err = c.WaitReady(context.Background(), ObjectRefs{Namespace: "agents", Deployment: "ctr-pull"})
	if !errors.Is(err, ErrImagePullBackoff) {
		t.Fatalf("WaitReady error=%v, want ErrImagePullBackoff", err)
	}
}

func TestClassifyProvisionError(t *testing.T) {
	quotaErr := apierrors.NewForbidden(corev1.Resource("resourcequotas"), "agents", errors.New("exceeded quota: cpu"))
	if err := classifyProvisionError("deployment", quotaErr); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("quota error=%v, want ErrQuotaExceeded", err)
	}
	if err := classifyProvisionError("pvc ctr-workspace", fmt.Errorf("wrapped: %w", ErrConflict)); !errors.Is(err, ErrPVCConflict) {
		t.Fatalf("pvc conflict=%v, want ErrPVCConflict", err)
	}
}

func TestReconcileRejectsSelectorTemplateLabelDrift(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Labels[LabelWorker] = "other-worker"
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(ctx, spec); err == nil || !errors.Is(err, ErrSpecDrift) {
		t.Fatalf("selector template label drift err=%v, want ErrSpecDrift", err)
	}
}

// injectServerDefaults 模拟 apiserver defaulting：真实集群会给提交后的对象注入
// pod 级与 container 级默认值（VPS live 验证实测：dnsPolicy/restartPolicy/
// schedulerName/terminationGracePeriodSeconds/serviceAccountName、probe 计数、
// protocol: TCP、terminationMessagePath 等）。fake clientset 不执行 defaulting，
// 因此测试手动注入以复现整体 DeepEqual 把默认值当 drift 的问题。
func injectServerDefaults(t *testing.T, cs *fake.Clientset, ctx context.Context, containerID string) {
	t.Helper()
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, containerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := &dep.Spec.Template.Spec
	pod.DNSPolicy = corev1.DNSClusterFirst
	pod.RestartPolicy = corev1.RestartPolicyAlways
	pod.SchedulerName = "default-scheduler"
	pod.TerminationGracePeriodSeconds = ptr.To(int64(30))
	pod.ServiceAccountName = "default"
	for i := range pod.Volumes {
		if vol := &pod.Volumes[i]; vol.ConfigMap != nil {
			vol.ConfigMap.DefaultMode = ptr.To(int32(420))
		}
	}
	ct := &pod.Containers[0]
	for i := range ct.Ports {
		ct.Ports[i].Protocol = corev1.ProtocolTCP
	}
	ct.TerminationMessagePath = corev1.TerminationMessagePathDefault
	ct.TerminationMessagePolicy = corev1.TerminationMessageReadFile
	ct.LivenessProbe.FailureThreshold = 3
	ct.LivenessProbe.SuccessThreshold = 1
	ct.LivenessProbe.TimeoutSeconds = 1
	ct.ReadinessProbe.FailureThreshold = 3
	ct.ReadinessProbe.TimeoutSeconds = 1
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc, err := cs.CoreV1().Services("agents").Get(ctx, containerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range svc.Spec.Ports {
		svc.Spec.Ports[i].Protocol = corev1.ProtocolTCP
	}
	if _, err := cs.CoreV1().Services("agents").Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileIgnoresServerSideDefaults(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	injectServerDefaults(t, cs, ctx, spec.ContainerID)

	actionsBefore := len(cs.Actions())
	result, err := c.Reconcile(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed {
		t.Fatal("server-side defaults must not be treated as drift")
	}
	for _, action := range cs.Actions()[actionsBefore:] {
		if verb := action.GetVerb(); verb == "update" || verb == "patch" {
			t.Fatalf("unexpected write action %q on %s", verb, action.GetResource().Resource)
		}
	}
}

func TestReconcileRepairsDriftAndKeepsServerDefaults(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	injectServerDefaults(t, cs, ctx, spec.ContainerID)
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "registry.invalid/old:tag"
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	result, err := c.Reconcile(ctx, spec)
	if err != nil || !result.Changed {
		t.Fatalf("reconcile result=%+v err=%v", result, err)
	}
	dep, err = cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != spec.Image.Repository+"@"+spec.Image.Digest {
		t.Fatalf("image=%q was not repaired", got)
	}
	pod := dep.Spec.Template.Spec
	if pod.DNSPolicy != corev1.DNSClusterFirst || pod.RestartPolicy != corev1.RestartPolicyAlways ||
		pod.SchedulerName != "default-scheduler" || pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != 30 {
		t.Fatalf("server-side defaults were clobbered: dnsPolicy=%q restartPolicy=%q scheduler=%q grace=%v",
			pod.DNSPolicy, pod.RestartPolicy, pod.SchedulerName, pod.TerminationGracePeriodSeconds)
	}
	if ct := pod.Containers[0]; len(ct.Ports) != 3 || ct.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Fatalf("container ports lost defaults: %+v", ct.Ports)
	}
	for _, vol := range pod.Volumes {
		if vol.ConfigMap != nil && (vol.ConfigMap.DefaultMode == nil || *vol.ConfigMap.DefaultMode != 420) {
			t.Fatalf("configmap volume defaultMode lost: %+v", vol.ConfigMap)
		}
	}
}

// TestReconcileBaselineDualKeySelectorNotDrift baseline 存量双键 selector
// （app legacy + worker）包含期望单键——子集语义不判 drift（review #94 F1：
// adopt 后首轮 reconcile 不得把刚纳管的容器判成 spec_drift）。
func TestReconcileBaselineDualKeySelectorNotDrift(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// 现网双键（baseline 形态）：app legacy 键叠加在 worker 单键之上
	dep.Spec.Selector.MatchLabels[LabelAppLegacy] = AppLegacyCodex
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	result, err := c.Reconcile(ctx, spec)
	if err != nil {
		t.Fatalf("双键 selector 含期望单键不应判 drift: %v", err)
	}
	if result.Changed {
		t.Fatal("子集语义下不应触发 Update")
	}
}

// —— #117 真删除（DeleteWithPVCs）——

// TestDeleteWithPVCsRemovesEverything 真删除全量：三工作对象 + 三 PVC + owned
// Secret（IPC Secret 随 Provision 创建，refs.Secret 已含）；幂等。
func TestDeleteWithPVCsRemovesEverything(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	refs, err := c.Provision(ctx, testSpec())
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if refs.Secret == "" {
		t.Fatal("前置：refs.Secret 应由 Provision 填充")
	}

	if err := c.DeleteWithPVCs(ctx, refs); err != nil {
		t.Fatalf("DeleteWithPVCs: %v", err)
	}
	for what, err := range map[string]error{
		"deployment": func() error { _, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); return err }(),
		"service":     func() error { _, err := cs.CoreV1().Services("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); return err }(),
		"configmap":   func() error { _, err := cs.CoreV1().ConfigMaps("agents").Get(ctx, "ctr-golden-config", metav1.GetOptions{}); return err }(),
		"pvc-codex":   func() error { _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, "ctr-golden-codex", metav1.GetOptions{}); return err }(),
		"secret":      func() error { _, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-golden-ipc", metav1.GetOptions{}); return err }(),
	} {
		if err == nil {
			t.Errorf("%s 应被真删除", what)
		}
	}
	// 幂等：对已删除集合重复成功
	if err := c.DeleteWithPVCs(ctx, refs); err != nil {
		t.Fatalf("重复 DeleteWithPVCs 应幂等: %v", err)
	}
}

// TestDeleteWithPVCsRejectsForeignObjects PVC 归属不符 → 全中止（含工作对象，
// 两阶段原子性对 PVC/Secret 同样成立）。
func TestDeleteWithPVCsRejectsForeignObjects(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	refs, err := c.Provision(ctx, testSpec())
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	// 篡改一块 PVC 归属
	pvc, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, "ctr-golden-codex", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pvc: %v", err)
	}
	pvc.Labels[LabelContainerID] = "someone-else"
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Update(ctx, pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("篡改 pvc labels: %v", err)
	}

	if err := c.DeleteWithPVCs(ctx, refs); err == nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("期望 ErrConflict，实际 %v", err)
	}
	// 原子性：任何对象都不得被删（deployment 代表工作对象集合）
	if _, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{}); err != nil {
		t.Errorf("冲突时 deployment 不应被删除: %v", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, "ctr-golden-workspace", metav1.GetOptions{}); err != nil {
		t.Errorf("冲突时未篡改的 PVC 也不应被删除: %v", err)
	}
}

// TestDeleteWithPVCsSecretOptional ref.Secret 为空（refs 不含 Secret）→ 只删
// 三对象 + PVC，不因缺 Secret 报错（partial refs 重建路径安全）。
func TestDeleteWithPVCsSecretOptional(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	refs, err := c.Provision(ctx, testSpec())
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	refs.Secret = ""
	if err := c.DeleteWithPVCs(ctx, refs); err != nil {
		t.Fatalf("无 Secret 的 DeleteWithPVCs: %v", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, "ctr-golden-paseo", metav1.GetOptions{}); err == nil {
		t.Errorf("PVC 应被删除")
	}
}

// TestReconcileReplicasDriftRepairsToZero 副本漂移修复（#117）：released 期望
// 0，人为扩回的副本被对拍修回。
func TestReconcileReplicasDriftRepairsToZero(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	if _, err := c.Provision(ctx, testSpec()); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	// 人为扩容（模拟 release 后被扩回 / Scale 0 失败残留）
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	dep.Spec.Replicas = int32Ptr(3)
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("scale up: %v", err)
	}

	spec := testSpec()
	spec.Replicas = int32Ptr(0) // released ⇒ workerSpec 推导
	result, err := c.Reconcile(ctx, spec)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !result.Changed {
		t.Fatal("副本漂移应报告 Changed")
	}
	dep, err = cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-get deployment: %v", err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("副本应被修回 0，got %v", dep.Spec.Replicas)
	}
}

// TestProvisionRescalesExistingDeployment 唤醒重供给的 k8s 实义回归（live
// #118 发现）：deployment 已存在（released 后 0 副本）时 Provision 必须把
// replicas 对齐到 spec 期望（1）——ensureObject 只验归属不更新会让唤醒的
// WaitReady 永远等不到 pod（ready_timeout 死循环）。
func TestProvisionRescalesExistingDeployment(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec() // Replicas nil = 模板默认 1
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("首次 Provision: %v", err)
	}
	// 模拟 release：缩到 0
	if err := c.Scale(ctx, k8sRefsOf(t, cs), 0); err != nil {
		t.Fatalf("scale 0: %v", err)
	}

	// wake 重供给：spec 推导 replicas=1 → Provision 应扩回
	one := int32(1)
	spec.Replicas = &one
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("唤醒重供给: %v", err)
	}
	dep, err := cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("重供给后副本应回 1，got %v", dep.Spec.Replicas)
	}

	// 释放路径重供给（replicas=&0 的 spec 打到 1 副本）也应向下对齐
	zero := int32(0)
	spec.Replicas = &zero
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatalf("release 期望供给: %v", err)
	}
	dep, err = cs.AppsV1().Deployments("agents").Get(ctx, "ctr-golden", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("replicas=0 期望应对齐，got %v", dep.Spec.Replicas)
	}
}

// k8sRefsOf 从 fake 集群现读对象名组装 refs（测试便利）。
func k8sRefsOf(t *testing.T, cs *fake.Clientset) ObjectRefs {
	t.Helper()
	return ObjectRefs{Namespace: "agents", Deployment: "ctr-golden", Service: "ctr-golden", ConfigMap: "ctr-golden-config"}
}
