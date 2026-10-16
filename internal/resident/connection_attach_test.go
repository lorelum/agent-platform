package resident

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
)

// secretFixture 以官方 fake clientset 装配真实 k8s.Client 与 IPCTokenSource：
// owned Secret 的 GET/CREATE/DELETE 与存在性全部由 fake 对象跟踪器裁决。
// Watch 由受控 watcher 承接（不产生事件、不模拟轮换）；fake 的 watch 不随 ctx
// 取消结束，清理时 Stop 以收尾 IPCTokenSource 的观察协程。
type secretFixture struct {
	cs     *fake.Clientset
	source *k8s.IPCTokenSource
}

func newSecretFixture(t *testing.T) secretFixture {
	t.Helper()
	cs := fake.NewSimpleClientset()
	watcher := watch.NewFake()
	cs.PrependWatchReactor("secrets", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, watcher, nil
	})
	t.Cleanup(watcher.Stop)
	client, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	source, err := k8s.NewIPCTokenSource(client)
	if err != nil {
		t.Fatal(err)
	}
	return secretFixture{cs: cs, source: source}
}

func (f secretFixture) exists(t *testing.T, id string) bool {
	t.Helper()
	_, err := f.cs.CoreV1().Secrets("agents").Get(context.Background(), k8s.IPCSecretName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// creates 统计 owned Secret 的 create 动作总数：凭据只由 token 获取路径创建，
// 撤销后任何迟到的 GetOrCreate 都会使该计数增加。
func (f secretFixture) creates() int {
	n := 0
	for _, a := range f.cs.Actions() {
		if a.GetResource().Resource == "secrets" && a.GetVerb() == "create" {
			n++
		}
	}
	return n
}

// gateRegistrar 在下一次 Unregister 处阻塞（已持容器锁），用于构造 release/purge 交错。
type gateRegistrar struct {
	*ManagerRegistrar
	mu      sync.Mutex
	hold    chan struct{}
	entered chan struct{}
}

// arm 装配一次性闸门：返回 entered（Unregister 已阻塞）与放行函数。
func (g *gateRegistrar) arm() (<-chan struct{}, func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	hold := make(chan struct{})
	entered := make(chan struct{})
	g.hold, g.entered = hold, entered
	return entered, func() { close(hold) }
}

func (g *gateRegistrar) Unregister(ctx context.Context, id string) error {
	g.mu.Lock()
	hold, entered := g.hold, g.entered
	g.hold, g.entered = nil, nil
	g.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return g.ManagerRegistrar.Unregister(ctx, id)
}

// closedLocalAddr 返回一个当前不可达的本地地址（拨号立即被拒绝，握手永不完成）。
func closedLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// newChannelRegistrar 装配真实 workerops.Manager（真实 TCP 拨号到不可达地址）+ ManagerRegistrar。
func newChannelRegistrar(t *testing.T, tokens workerops.TokenSource) (*workerops.Manager, *ManagerRegistrar) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := workerops.NewManager(logger, tokens)
	return mgr, NewManagerRegistrar(mgr, tokens, "agents", closedLocalAddr(t), logger)
}

// seedRunningContainer 写入 running 行，refs 完整（与首次供给/纳管后的持久化形态一致）。
func seedRunningContainer(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	refs, err := json.Marshal(storage.K8sRefs{
		Deployment: id, Service: id, ConfigMap: id + "-config",
		PVCs:     []string{id + "-workspace", id + "-codex", id + "-paseo"},
		Complete: true, Source: "provisioned",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateContainer(context.Background(), &storage.Container{
		ID: id, Name: id, Framework: "codex", Status: "running", K8sRefsJSON: string(refs),
	}); err != nil {
		t.Fatal(err)
	}
}

func awaitCond(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitDone(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}

// settleChannel 收敛 handle 的异步副作用后再断言：handle 只能由同步的 Attach/Register
// 创建；创建后其首次连接尝试先读取 token（可能创建 Secret）再拨号，拨号失败才置位
// LastErrorClass。无 handle 则不存在任何待发生的异步动作。
func settleChannel(t *testing.T, mgr *workerops.Manager, id string) {
	t.Helper()
	if _, ok := mgr.Snapshot(id); !ok {
		return
	}
	awaitCond(t, 5*time.Second, "first connection attempt of "+id+" settled", func() bool {
		snap, _ := mgr.Snapshot(id)
		return snap.LastErrorClass != ""
	})
}

// 陈旧 running 快照（读取后、容器锁前）与 release 交错：对拍必须在锁内重读状态，
// 释放已提交后不得重新登记通道，也不得复活已撤销的 IPC 凭据。
func TestReconcileStaleRunningSnapshotDoesNotReattachAfterRelease(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedRunningContainer(t, store, "ctr-stale")
	fx := newSecretFixture(t)
	if _, err := fx.source.GetOrCreate(ctx, "ctr-stale"); err != nil {
		t.Fatal(err)
	}
	mgr, reg := newChannelRegistrar(t, fx.source)
	t.Cleanup(func() { _ = mgr.Unregister(ctx, "ctr-stale") })
	gate := &gateRegistrar{ManagerRegistrar: reg}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, gate, lifecycleConfig(), nil)

	// Release 在容器锁内阻塞于 Unregister（CAS 尚未提交）时启动陈旧快照对拍。
	entered, release := gate.arm()
	releaseErr := make(chan error, 1)
	go func() { releaseErr <- creator.Release(ctx, "ctr-stale") }()
	awaitDone(t, entered, "release reached unregister")
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		NewReconciler(creator, nil).reconcileContainer(ctx, storage.Container{ID: "ctr-stale", Status: "running"})
	}()
	release()
	if err := <-releaseErr; err != nil {
		t.Fatalf("release: %v", err)
	}
	awaitDone(t, reconciled, "stale reconcile finished")
	settleChannel(t, mgr, "ctr-stale")

	got, err := store.GetContainer(ctx, "ctr-stale")
	if err != nil || got.Status != "released" {
		t.Fatalf("status after release: %+v %v", got, err)
	}
	if _, ok := mgr.Snapshot("ctr-stale"); ok {
		t.Fatal("stale running snapshot re-attached a released container")
	}
	if fx.exists(t, "ctr-stale") {
		t.Fatal("revoked IPC credential revived by stale reconcile")
	}
	if n := fx.creates(); n != 1 {
		t.Fatalf("owned IPC secret created %d times, want only the pre-release seed", n)
	}
	op.mu.Lock()
	resumes := op.resumeCalls
	op.mu.Unlock()
	if resumes != 0 {
		t.Fatalf("stale reconcile resumed retained resources: %d", resumes)
	}
	// released⇒0 对拍（#117）经 operator.Reconcile 进行，必须以 replicas=0 收敛；
	// 陈旧快照不得把容器以运行态规格重建。
	if spec := op.lastProvisionSpec(); spec != nil && (spec.Replicas == nil || *spec.Replicas != 0) {
		t.Fatalf("stale reconcile must converge released container to replicas=0, got %+v", *spec)
	}
}

// 同一交错扩展到 purge：行已删除后，陈旧快照不得重新登记通道或复活凭据。
func TestReconcileStaleRunningSnapshotDoesNotReattachAfterPurge(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedRunningContainer(t, store, "ctr-purged")
	fx := newSecretFixture(t)
	if _, err := fx.source.GetOrCreate(ctx, "ctr-purged"); err != nil {
		t.Fatal(err)
	}
	mgr, reg := newChannelRegistrar(t, fx.source)
	t.Cleanup(func() { _ = mgr.Unregister(ctx, "ctr-purged") })
	gate := &gateRegistrar{ManagerRegistrar: reg}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, gate, lifecycleConfig(), nil)
	if err := creator.Release(ctx, "ctr-purged"); err != nil {
		t.Fatalf("release before purge: %v", err)
	}

	entered, release := gate.arm()
	purgeErr := make(chan error, 1)
	go func() { purgeErr <- creator.Purge(ctx, "ctr-purged") }()
	awaitDone(t, entered, "purge reached unregister")
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		NewReconciler(creator, nil).reconcileContainer(ctx, storage.Container{ID: "ctr-purged", Status: "running"})
	}()
	release()
	if err := <-purgeErr; err != nil {
		t.Fatalf("purge: %v", err)
	}
	awaitDone(t, reconciled, "stale reconcile finished")
	settleChannel(t, mgr, "ctr-purged")

	if _, err := store.GetContainer(ctx, "ctr-purged"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("row after purge: %v", err)
	}
	if _, ok := mgr.Snapshot("ctr-purged"); ok {
		t.Fatal("stale running snapshot re-attached a purged container")
	}
	if fx.exists(t, "ctr-purged") {
		t.Fatal("purged IPC credential revived by stale reconcile")
	}
	if n := fx.creates(); n != 1 {
		t.Fatalf("owned IPC secret created %d times, want only the pre-release seed", n)
	}
}

// running 仅缺连接登记：首轮对拍即为全部实例发起登记意图（不等待健康、不等待彼此），
// 连接管理经真实 IPCTokenSource 获取凭据，且不经 Resume 恢复保留资源。
func TestReconcileAttachesRunningChannelsWithoutResumeOrHealthWait(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	ids := []string{"ctr-a", "ctr-b"}
	for _, id := range ids {
		seedRunningContainer(t, store, id)
	}
	fx := newSecretFixture(t)
	mgr, reg := newChannelRegistrar(t, fx.source)
	for _, id := range ids {
		id := id
		t.Cleanup(func() { _ = mgr.Unregister(ctx, id) })
	}
	op := &fakeOperator{}
	creator := NewCreator(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)

	start := time.Now()
	if err := NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// 旧路径串行 Register 每实例最多等待 15s；登记意图必须立即完成。
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("reconcile blocked on channel health: %v", elapsed)
	}
	for _, id := range ids {
		if _, ok := mgr.Snapshot(id); !ok {
			t.Fatalf("running %s has no channel after first cycle", id)
		}
	}
	for _, id := range ids {
		settleChannel(t, mgr, id)
		if !fx.exists(t, id) {
			t.Fatalf("connection management of %s did not obtain its IPC credential", id)
		}
	}
	if n := fx.creates(); n != len(ids) {
		t.Fatalf("owned IPC secrets created %d times, want %d", n, len(ids))
	}
	op.mu.Lock()
	resumes := op.resumeCalls
	op.mu.Unlock()
	if resumes != 0 {
		t.Fatalf("channel attach must not Resume retained resources: %d", resumes)
	}
}

// 首次列表读取失败不得终止对拍：后续周期仍补齐 running 的连接登记。
func TestReconcileRecoversChannelAfterFailedListing(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedRunningContainer(t, store, "ctr-list")
	fx := newSecretFixture(t)
	mgr, reg := newChannelRegistrar(t, fx.source)
	t.Cleanup(func() { _ = mgr.Unregister(ctx, "ctr-list") })
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, reg, lifecycleConfig(), nil)
	r := NewReconciler(creator, nil)

	failed, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.ReconcileOnce(failed); err == nil {
		t.Fatal("list failure must surface as a cycle error")
	}
	if _, ok := mgr.Snapshot("ctr-list"); ok {
		t.Fatal("channel attached without a successful list")
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr.Snapshot("ctr-list"); !ok {
		t.Fatal("next successful cycle did not restore the missing channel registration")
	}
	settleChannel(t, mgr, "ctr-list")
	if !fx.exists(t, "ctr-list") {
		t.Fatal("restored channel did not obtain its IPC credential")
	}
}

// unavailable 模式没有远程通道：登记意图必须显式失败，不得报告已创建 handle。
func TestUnavailableRegistrarAttachFailsExplicitly(t *testing.T) {
	created, err := NewUnavailableRuntimeRegistrar().Attach("ctr-none", k8s.ObjectRefs{})
	if created || !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("unavailable Attach: created=%v err=%v", created, err)
	}
}
