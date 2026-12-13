package usecase_test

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

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// gateRegistrar 在下一次 Unregister 处阻塞（已持容器锁），用于构造 release/purge 交错。
type gateRegistrar struct {
	*workerops.ManagerRegistrar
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
func newChannelRegistrar(t *testing.T, tokens workerops.TokenSource) (*workerops.Manager, *workerops.ManagerRegistrar) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := workerops.NewManager(logger, tokens)
	return mgr, workerops.NewManagerRegistrar(mgr, tokens, "agents", closedLocalAddr(t), logger)
}

// seedRunningContainer 写入 running 行，refs 完整（与首次供给/纳管后的持久化形态一致）。
func seedRunningContainer(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	refs, err := json.Marshal(environment.K8sRefs{
		Deployment: id, Service: id, ConfigMap: id + "-config",
		VolumeClaims:   map[string]string{"workspace": id + "-workspace", "codex-home": id + "-codex", "paseo-home": id + "-paseo"},
		IdentitySecret: id + "-paseo-identity",
		Complete:       true, Source: "provisioned",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := createFixtureContainer(store, context.Background(), &environment.Container{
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

func assertReleasedRow(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	got, err := store.GetContainer(context.Background(), id)
	if err != nil || got.Status != "released" {
		t.Fatalf("status after release: %+v %v", got, err)
	}
}

func assertPurgedRow(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	if _, err := store.GetContainer(context.Background(), id); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("row after purge: %v", err)
	}
}

// 陈旧 running 快照（读取后、容器锁前）与撤销（release / purge）交错：对拍必须在锁内
// 重读状态，撤销提交后不得重新登记通道，也不得复活已撤销的 IPC 凭据。
// purge 的前置 Release 先撤销凭据并置 released，再删行。
func TestReconcileStaleRunningSnapshotAfterRevocation(t *testing.T) {
	cases := []struct {
		name       string
		preRelease bool
		revoke     func(c *environment.Service, ctx context.Context, id string) error
		verifyRow  func(t *testing.T, store *storage.Store, id string)
	}{
		{name: "release", revoke: (*environment.Service).Release, verifyRow: assertReleasedRow},
		{name: "purge", preRelease: true, revoke: (*environment.Service).Purge, verifyRow: assertPurgedRow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			id := "ctr-" + tc.name
			store := openLifecycleStore(t)
			seedRunningContainer(t, store, id)
			fx := k8stest.NewTokenFixture(t)
			if _, err := fx.Source.GetOrCreate(ctx, id); err != nil {
				t.Fatal(err)
			}
			mgr, reg := newChannelRegistrar(t, fx.Source)
			t.Cleanup(func() { _ = mgr.Unregister(ctx, id) })
			gate := &gateRegistrar{ManagerRegistrar: reg}
			op := &fakeOperator{}
			snapshotStore := &snapshotLifecycleStore{Store: store}
			creator := environment.NewService(snapshotStore, op, fakeWaiter{}, gate, lifecycleConfig(), nil)
			if tc.preRelease {
				if err := creator.Release(ctx, id); err != nil {
					t.Fatalf("release before purge: %v", err)
				}
			}

			// 撤销在容器锁内阻塞于 Unregister（CAS 尚未提交）时启动陈旧快照对拍。
			entered, proceed := gate.arm()
			revokeErr := make(chan error, 1)
			snapshotStore.afterList = func() {
				go func() { revokeErr <- tc.revoke(creator, ctx, id) }()
				awaitDone(t, entered, tc.name+" reached unregister")
			}
			reconciled := make(chan struct{})
			go func() {
				defer close(reconciled)
				if err := environment.NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
					t.Error(err)
				}
			}()
			awaitDone(t, entered, tc.name+" reached unregister")
			proceed()
			if err := <-revokeErr; err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			awaitDone(t, reconciled, "stale reconcile finished")
			settleChannel(t, mgr, id)

			if _, ok := mgr.Snapshot(id); ok {
				t.Fatal("stale running snapshot re-attached a revoked container")
			}
			if fx.Exists(t, id) {
				t.Fatal("revoked IPC credential revived by stale reconcile")
			}
			tc.verifyRow(t, store, id)
			op.mu.Lock()
			resumes := op.resumeCalls
			op.mu.Unlock()
			if resumes != 0 {
				t.Fatalf("stale reconcile resumed retained resources: %d", resumes)
			}
		})
	}
}

// running 仅缺连接登记：首轮对拍即为全部实例发起登记意图（不等待健康、不等待彼此），
// 连接管理经真实 IPCTokenSource 获取凭据，且不经 Resume 恢复保留资源。首次列表读取失败
// 不得终止对拍：失败轮不登记，后续成功轮补齐。
func TestReconcileAttachesRunningChannelsWithoutResumeOrHealthWait(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	ids := []string{"ctr-a", "ctr-b"}
	for _, id := range ids {
		seedRunningContainer(t, store, id)
	}
	fx := k8stest.NewTokenFixture(t)
	mgr, reg := newChannelRegistrar(t, fx.Source)
	for _, id := range ids {
		id := id
		t.Cleanup(func() { _ = mgr.Unregister(ctx, id) })
	}
	op := &fakeOperator{}
	_, creator := newLifecycleServices(store, op, fakeWaiter{}, reg, lifecycleConfig(), nil)
	r := environment.NewReconciler(creator, nil)

	failed, cancel := context.WithCancel(ctx)
	cancel()
	if err := r.ReconcileOnce(failed); err == nil {
		t.Fatal("list failure must surface as a cycle error")
	}
	for _, id := range ids {
		if _, ok := mgr.Snapshot(id); ok {
			t.Fatalf("channel %s attached without a successful list", id)
		}
	}

	start := time.Now()
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// 旧路径串行 Register 每实例最多等待 15s；登记意图必须立即完成。
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("reconcile blocked on channel health: %v", elapsed)
	}
	for _, id := range ids {
		if _, ok := mgr.Snapshot(id); !ok {
			t.Fatalf("running %s has no channel after successful cycle", id)
		}
	}
	for _, id := range ids {
		settleChannel(t, mgr, id)
		if !fx.Exists(t, id) {
			t.Fatalf("connection management of %s did not obtain its IPC credential", id)
		}
	}
	op.mu.Lock()
	resumes := op.resumeCalls
	op.mu.Unlock()
	if resumes != 0 {
		t.Fatalf("channel attach must not Resume retained resources: %d", resumes)
	}
}

func TestLegacyResidentDoesNotAcquireRuntimeRegistration(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	id := "ctr-legacy"
	raw, err := json.Marshal(environment.K8sRefs{Deployment: id, Service: id, ConfigMap: id + "-config", PVCs: []string{id + "-workspace", id + "-codex", id + "-paseo"}, Complete: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "codex", Status: "running", K8sRefsJSON: string(raw)}); err != nil {
		t.Fatal(err)
	}
	fx := k8stest.NewTokenFixture(t)
	manager, registrar := newChannelRegistrar(t, fx.Source)
	t.Cleanup(func() { _ = manager.Unregister(ctx, id) })
	_, creator := newLifecycleServices(store, fx.Client, nil, registrar, lifecycleConfig(), nil)
	if err := environment.NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, exists := manager.Snapshot(id); exists {
		t.Fatal("legacy record acquired a runtime registration before explicit maintenance switch")
	}
	if fx.Exists(t, id) {
		t.Fatal("legacy record acquired a new IPC credential")
	}
	fx.AssertNoMutations(t)
}

// snapshotLifecycleStore lets public reconciliation consume a genuinely stale list.
type snapshotLifecycleStore struct {
	*storage.Store
	afterList func()
}

func (s *snapshotLifecycleStore) ListContainers(ctx context.Context) ([]environment.Container, error) {
	rows, err := s.Store.ListContainers(ctx)
	if err == nil && s.afterList != nil {
		s.afterList()
	}
	return rows, err
}
