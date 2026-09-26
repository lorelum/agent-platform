// Package lifecycle 负责容器供给的最小编排。
//
// 创建链路由本包统一串联 storage、k8s WorkerOperator 与 runtime 注册器；
// client-go 类型只停留在 internal/k8s。reconcile（repair-only）、idle 回收
// 与 IPC 部署化（TCP transport）均已落地（ADR 0005/0006）。
package lifecycle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

var (
	ErrRuntimeUnavailable   = errors.New("lifecycle: runtime unavailable")
	ErrOperatorUnavailable  = errors.New("lifecycle: Kubernetes operator unavailable")
	ErrUnsupportedFramework = errors.New("lifecycle: unsupported framework")
)

const (
	DefaultCPURequest    = "250m"
	DefaultMemoryRequest = "512Mi"
	DefaultCPULimit      = "2"
	DefaultMemoryLimit   = "4Gi"

	provisionTimeout  = 120 * time.Second
	readyTimeout      = 300 * time.Second
	registerTimeout   = 60 * time.Second
	writeTimeout      = 10 * time.Second
	activateOpTimeout = 30 * time.Second
	// reloadTimeout pod 内热载（#174）的 CP 侧预算：覆盖 TS 侧分段预算
	//（hash 等待 120s + supervisorctl 30s + 重连等待 90s）+ 轮询/往返余量。
	// 重连预算 v2.12 起 90s（v2.11 live 教训：supervisord stopwaitsecs 默认 10s
	// ×两程序串行 stop + ws 指数退避节奏，45s 预算被 31s/63s 尝试窗口跨过）。
	// 链体在后台 goroutine（202 异步语义），长预算不占请求连接。
	reloadTimeout = 260 * time.Second
)

// RuntimeRegistrar 是部署态 runtime 连接管理器的窄接口。M2-d 提供真实实现；
// b2 在此之前使用显式失败的 unavailable 实现，禁止用恒成功 noop 制造虚假 running。
type RuntimeRegistrar interface {
	Register(context.Context, string, k8s.ObjectRefs) error
	Unregister(context.Context, string) error
}

type unavailableRuntimeRegistrar struct{}

func NewUnavailableRuntimeRegistrar() RuntimeRegistrar { return unavailableRuntimeRegistrar{} }
func (unavailableRuntimeRegistrar) Register(context.Context, string, k8s.ObjectRefs) error {
	return ErrRuntimeUnavailable
}
func (unavailableRuntimeRegistrar) Unregister(context.Context, string) error {
	return ErrRuntimeUnavailable
}

type ReadyWaiter interface {
	WaitReady(context.Context, k8s.ObjectRefs) error
}

// CatalogReloader 是 catalog 生效的 pod 内热载通道（#174，ActivitySource
// 同款 consumer 接口模式：lifecycle 不 import internal/runtime 的调用面；
// main 以适配器装配真实现，测试注入 fake）。nil（未装配）时激活链走既有
// 全量 pod 重建路径。三类失败（旧 worker 的 methodNotFound / 通道断与超时 /
// supervisorctl 失败）经 error 统一上抛，由激活链落全量重建兜底。
type CatalogReloader interface {
	// ReloadCatalog 让 worker 内 codex/paseo 进程加载期望 catalog：agent-runtime
	// 等 ConfigMap 文件 hash 与 catalogSHA256 匹配后 supervisorctl 重启两程序
	// 并等 app-server 重连。restarted=false = 期望内容已生效（幂等重入）。
	ReloadCatalog(ctx context.Context, containerID, catalogSHA256 string) (restarted bool, err error)
}

// CreateRequest 是 HTTP 层解码后的创建请求。JSON 原文由调用方先规范化并
// 计算 request hash，lifecycle 不接触 HTTP 类型。
type CreateRequest struct {
	Name             string
	Framework        string
	ResourcesJSON    string
	ConfigJSON       string
	CatalogProfileID string
	IdempotencyKey   string
	RequestHash      string
}

type containerOperationLocks struct {
	mu    sync.Mutex
	locks map[string]*containerOperationLock
}

type containerOperationLock struct {
	mu   sync.Mutex
	refs int
}

func newContainerOperationLocks() containerOperationLocks {
	return containerOperationLocks{locks: make(map[string]*containerOperationLock)}
}

// lock serializes operations for one container only. Long-running Kubernetes
// calls for different containers must remain independent.
func (l *containerOperationLocks) lock(id string) func() {
	l.mu.Lock()
	op := l.locks[id]
	if op == nil {
		op = &containerOperationLock{}
		l.locks[id] = op
	}
	op.refs++
	l.mu.Unlock()

	op.mu.Lock()
	return func() {
		op.mu.Unlock()
		l.mu.Lock()
		op.refs--
		if op.refs == 0 && l.locks[id] == op {
			delete(l.locks, id)
		}
		l.mu.Unlock()
	}
}

// Creator 是容器创建与 release 编排器。
type Creator struct {
	store    *storage.Store
	operator k8s.WorkerOperator
	waiter   ReadyWaiter
	runtime  RuntimeRegistrar
	reloader CatalogReloader
	cfg      *config.Config
	logger   *slog.Logger
	ops      containerOperationLocks

	failureMu        sync.Mutex
	failureAuditSeen map[string]string
}

// SetCatalogReloader 装配 catalog pod 内热载通道（#174；main 在 tcp 部署态
// 装配 ManagerRegistrar，stdio 开发态不装 = 激活链走全量重建）。
func (c *Creator) SetCatalogReloader(r CatalogReloader) { c.reloader = r }

func NewCreator(store *storage.Store, operator k8s.WorkerOperator, waiter ReadyWaiter, runtime RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) *Creator {
	if runtime == nil {
		runtime = NewUnavailableRuntimeRegistrar()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Creator{store: store, operator: operator, waiter: waiter, runtime: runtime, cfg: cfg, logger: logger, ops: newContainerOperationLocks(), failureAuditSeen: make(map[string]string)}
}

// Submit 原子登记容器后启动后台供给流程。返回 replay=true 表示幂等重放。
func (c *Creator) Submit(ctx context.Context, req CreateRequest) (storage.Container, bool, error) {
	if c.store == nil {
		return storage.Container{}, false, errors.New("lifecycle: nil storage")
	}
	if c.operator == nil || c.waiter == nil {
		return storage.Container{}, false, ErrOperatorUnavailable
	}
	if req.Name == "" || len(req.Name) > 256 {
		return storage.Container{}, false, fmt.Errorf("invalid container name: %w", storage.ErrInvalid)
	}
	if req.Framework != "codex" {
		return storage.Container{}, false, fmt.Errorf("framework %q unavailable: %w", req.Framework, ErrUnsupportedFramework)
	}
	if req.ResourcesJSON == "" {
		req.ResourcesJSON = defaultResourcesJSON()
	}
	resources, err := storage.ParseResourceSpec([]byte(req.ResourcesJSON))
	if err != nil {
		return storage.Container{}, false, err
	}
	if resources.Requests.CPU == "" || resources.Requests.Memory == "" || resources.Limits.CPU == "" || resources.Limits.Memory == "" {
		return storage.Container{}, false, fmt.Errorf("resource requests and limits are required: %w", storage.ErrInvalid)
	}
	if req.ConfigJSON == "" {
		req.ConfigJSON = "{}"
	}
	if _, err := storage.ParseDesiredConfig([]byte(req.ConfigJSON)); err != nil {
		return storage.Container{}, false, err
	}
	if req.CatalogProfileID != "" {
		profile, err := c.store.GetCatalogProfile(ctx, req.CatalogProfileID)
		if err != nil {
			return storage.Container{}, false, err
		}
		if profile.Framework != req.Framework {
			return storage.Container{}, false, fmt.Errorf("catalog profile framework mismatch: %w", storage.ErrConflict)
		}
		// 渲染级校验前移（#111 / review #112 F1 全深度）：坏 data_json 在绑定
		// 时即拒绝，不留到 provision/reconcile 才爆（那两条链会把容器打到
		// failed / 周期报错）。
		if err := k8s.ValidateCatalogData(profile.DataJSON); err != nil {
			return storage.Container{}, false, fmt.Errorf("catalog profile %s: %w", req.CatalogProfileID, err)
		}
	}

	id, err := newContainerID()
	if err != nil {
		return storage.Container{}, false, err
	}
	container := &storage.Container{ID: id, Name: req.Name, Framework: req.Framework, Status: "creating", ResourcesJSON: req.ResourcesJSON, ConfigJSON: req.ConfigJSON, CatalogProfileID: req.CatalogProfileID, DesiredRevision: 0}
	var created storage.Container
	var replay bool
	for attempt := 0; attempt < 2; attempt++ {
		created, replay, err = c.store.CreateContainerIdempotent(ctx, container, req.IdempotencyKey, req.RequestHash, c.maxContainers())
		if err == nil || replay {
			break
		}
		// 只有确认生成的 ID 已被占用时才重试；name/idempotency 冲突不能靠换 ID 解决。
		if !errors.Is(err, storage.ErrConflict) {
			return storage.Container{}, false, err
		}
		if _, lookupErr := c.store.GetContainer(ctx, container.ID); !errors.Is(lookupErr, storage.ErrNotFound) {
			if attempt == 0 {
				container.ID, err = newContainerID()
				if err != nil {
					return storage.Container{}, false, err
				}
				continue
			}
		}
		return storage.Container{}, false, err
	}
	if err != nil {
		return storage.Container{}, false, err
	}
	if replay {
		return created, true, nil
	}
	c.audit("container.create.accepted", "container:"+created.ID, map[string]any{"request_hash": req.RequestHash})
	go c.provision(created)
	return created, false, nil
}

func (c *Creator) namespace() string {
	if c.cfg != nil && c.cfg.K8sNamespace != "" {
		return c.cfg.K8sNamespace
	}
	return "agents"
}

func (c *Creator) maxContainers() int {
	if c.cfg == nil || c.cfg.MaxContainers <= 0 {
		return 10
	}
	return c.cfg.MaxContainers
}

func (c *Creator) provision(container storage.Container) {
	unlock := c.ops.lock(container.ID)
	defer unlock()
	c.provisionLocked(container)
}

func (c *Creator) provisionLocked(container storage.Container) {
	c.provisionLockedWithContext(context.Background(), container)
}

func (c *Creator) provisionLockedWithContext(parent context.Context, container storage.Container) {
	ctx, cancel := context.WithTimeout(parent, provisionTimeout)
	defer cancel()
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		c.fail(container.ID, "spec", err)
		return
	}
	refs, err := c.operator.Provision(ctx, spec)
	if parent.Err() != nil {
		return
	}
	storageRefs := storageRefsFromK8s(refs, false)
	if writeErr := c.writeRefsWithContext(parent, container.ID, storageRefs); writeErr != nil {
		c.logger.Error("write partial Kubernetes refs", "container", container.ID, "err", writeErr)
	}
	if err != nil {
		c.fail(container.ID, "provision", err)
		return
	}
	storageRefs.Complete = true
	storageRefs.Source = "provisioned"
	if err := c.writeRefs(container.ID, storageRefs); err != nil {
		c.fail(container.ID, "refs", err)
		return
	}

	readyCtx, readyCancel := context.WithTimeout(parent, readyTimeout)
	err = c.waiter.WaitReady(readyCtx, refs)
	readyCancel()
	if parent.Err() != nil {
		return
	}
	if err != nil {
		c.fail(container.ID, "ready", err)
		return
	}
	registerCtx, registerCancel := context.WithTimeout(parent, registerTimeout)
	err = c.runtime.Register(registerCtx, container.ID, refs)
	registerCancel()
	if parent.Err() != nil {
		return
	}
	if err != nil {
		c.fail(container.ID, "register", err)
		return
	}
	statusCtx, statusCancel := context.WithTimeout(parent, writeTimeout)
	err = c.setStatusGuarded(statusCtx, container.ID, container.Status, "running")
	statusCancel()
	if err != nil {
		unregisterCtx, unregisterCancel := context.WithTimeout(context.Background(), registerTimeout)
		_ = c.runtime.Unregister(unregisterCtx, container.ID)
		unregisterCancel()
		c.fail(container.ID, "status", err)
		return
	}
	c.clearFailureAudit(container.ID)
	c.audit("container.create.running", "container:"+container.ID, map[string]any{"status": "running"})
}

// ActivateCatalogProfile 受理 catalog profile 激活（issue #111，异步 202 语义；
// 生效机制 #174）：同步段只做受理校验（容器 running、profile 存在、framework
// 匹配、data_json 可渲染），链体在后台 goroutine 执行——生效等待（pod 内热载
// 最长 ~3.5min / 全量重建 30s+）不占 HTTP 连接。
// 链：DB 写期望态 → Reconcile patch CM → 生效（#174：优先 pod 内热载，IPC
// 不可用退回一次 pod 重建 → WaitReady → IPC 重注册）。失败显式审计
//（container.catalog.failed / reload_fallback），不自动回滚、不静默半完成
//（mid-chain 人工介入）。
func (c *Creator) ActivateCatalogProfile(ctx context.Context, containerID, profileID string) error {
	if c.store == nil {
		return errors.New("lifecycle: nil storage")
	}
	if c.operator == nil || c.waiter == nil {
		return ErrOperatorUnavailable
	}
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return err
	}
	if container.Status != "running" {
		return fmt.Errorf("%w: 容器状态 %q，仅 running 可激活 catalog profile", storage.ErrConflict, container.Status)
	}
	profile, err := c.store.GetCatalogProfile(ctx, profileID)
	if err != nil {
		return err
	}
	if profile.Framework != container.Framework {
		return fmt.Errorf("%w: catalog profile framework %q 与容器 %q 不符", storage.ErrConflict, profile.Framework, container.Framework)
	}
	if err := k8s.ValidateCatalogData(profile.DataJSON); err != nil {
		return fmt.Errorf("catalog profile %s: %w", profileID, err)
	}
	c.audit("container.catalog.accepted", "container:"+containerID, map[string]any{"profile": profileID})
	go func() {
		// 后台链不受请求生命周期约束；容器锁把链与 provision/reconcile 串行。
		if err := c.activateCatalogProfileChain(containerID, profileID); err != nil {
			c.logger.Error("catalog activation failed", "container", containerID, "profile", profileID, "err", err)
			c.audit("container.catalog.failed", "container:"+containerID, map[string]any{"profile": profileID, "err": err.Error()})
		}
	}()
	return nil
}

func (c *Creator) activateCatalogProfileChain(containerID, profileID string) error {
	unlock := c.ops.lock(containerID)
	defer unlock()
	ctx := context.Background()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return err
	}
	// 锁内重验：受理与持锁之间容器可能已被 release/置 failed。
	if container.Status != "running" {
		return fmt.Errorf("%w: 容器状态 %q（受理后变化）", storage.ErrConflict, container.Status)
	}
	profile, err := c.store.GetCatalogProfile(ctx, profileID)
	if err != nil {
		return err
	}
	if profile.Framework != container.Framework {
		return fmt.Errorf("%w: catalog profile framework %q 与容器 %q 不符", storage.ErrConflict, profile.Framework, container.Framework)
	}
	entries, err := k8s.ParseCatalogEntries(profile.DataJSON)
	if err != nil {
		return fmt.Errorf("catalog profile %s: %w", profileID, err)
	}
	// 顺序硬约束（#111）：先写 DB 期望态，再 patch CM——60s 周期 reconcile 以
	// DB 期望态对拍 CM，顺序颠倒会把刚 patch 的 CM 当 drift 修回（仓库已三起）。
	if err := c.store.SetContainerCatalogProfile(ctx, containerID, profileID); err != nil {
		return err
	}
	container.CatalogProfileID = profileID
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		return err
	}
	rendered, err := k8s.RenderModelCatalog(k8s.DefaultConfigProjection().ModelCatalogJSON, entries)
	if err != nil {
		// 不可达兜底：受理段已做同源校验；防御 embed 模板与 entries 组合漂移。
		return fmt.Errorf("render model catalog from profile %s: %w", profileID, err)
	}
	opCtx, opCancel := context.WithTimeout(ctx, activateOpTimeout)
	result, err := c.operator.Reconcile(opCtx, spec)
	opCancel()
	if err != nil {
		return fmt.Errorf("reconcile configmap: %w", err)
	}
	refs := refsFromStoredOrID(container, c.namespace())
	// pod 内热载（#174）：IPC 指示 agent-runtime 等文件 hash 匹配（kubelet 刷新
	// 窗口内不重读旧 catalog）后 supervisorctl 只重启 codex-app-server 与
	// paseo-daemon——pod 与可写层不动、IPC/paseo 通道不断，在途 turn 中断由
	// #126/#129 重连对账收敛。无论 CM 是否变化都调用：TS 侧按上次生效 hash
	// 幂等判定（CM 未变且已生效 → restarted=false 零重启；上次链断在 CM patch
	// 后、生效前 → 本次补齐收敛，优于旧口径的人工 restart）。
	if c.reloader != nil {
		reloadCtx, reloadCancel := context.WithTimeout(ctx, reloadTimeout)
		restarted, reloadErr := c.reloader.ReloadCatalog(reloadCtx, containerID, sha256Hex(rendered))
		reloadCancel()
		if reloadErr == nil {
			c.audit("container.catalog.activated", "container:"+containerID, map[string]any{"profile": profileID, "mode": "in-pod", "restarted": restarted})
			return nil
		}
		// 三类失败（旧 worker 的 methodNotFound / 通道断与超时 / supervisorctl
		// 失败）统一退回下方全量重建，不静默半完成；降级显式留痕。
		c.logger.Warn("catalog pod 内热载失败，退回全量 pod 重建", "container", containerID, "profile", profileID, "err", reloadErr)
		c.audit("container.catalog.reload_fallback", "container:"+containerID, map[string]any{"profile": profileID, "err": reloadErr.Error()})
	} else if !result.ConfigMapChanged {
		// CM 已与期望态一致 = 重复激活：不吃重建窗口直接完成（幂等，#111 验收）。
		// ConfigMapChanged（#174）替代旧 Changed 粗粒度信号：Deployment/Service
		// 的 drift 修复不再误触发生效语义。已知边界：上次链在 CM patch 后、
		// Restart 前中断时，本次不隐式补挂——人工 restart 收敛（issue 拍板）。
		c.audit("container.catalog.activated", "container:"+containerID, map[string]any{"profile": profileID, "mode": "none", "restarted": false})
		return nil
	}
	// 全量 pod 重建（#111 原生效口径；#174 起退为兜底路径）：catalog 对 codex
	// 为 startup-only，一次重建窗口 4500/6767/4600 全断一次、在途 turn 中断（#92）。
	restartCtx, restartCancel := context.WithTimeout(ctx, activateOpTimeout)
	err = c.operator.Restart(restartCtx, refs)
	restartCancel()
	if err != nil {
		return fmt.Errorf("restart deployment: %w", err)
	}
	// 完成判据（#111）：pod Ready + IPC 重注册。WaitReady 在 rollout 早期可能
	// 看到旧 pod Ready 立即通过——重注册后的断线重连（Manager serve 循环）保证
	// 最终落在新 pod；runtime instance id 变化是生效的外部观察信号。
	readyCtx, readyCancel := context.WithTimeout(ctx, readyTimeout)
	err = c.waiter.WaitReady(readyCtx, refs)
	readyCancel()
	if err != nil {
		return fmt.Errorf("wait ready: %w", err)
	}
	registerCtx, registerCancel := context.WithTimeout(ctx, registerTimeout)
	err = c.runtime.Register(registerCtx, containerID, refs)
	registerCancel()
	if err != nil {
		return fmt.Errorf("re-register runtime: %w", err)
	}
	c.audit("container.catalog.activated", "container:"+containerID, map[string]any{"profile": profileID, "mode": "full-rebuild", "restarted": true})
	return nil
}

// RetryRegister 注册恢复轻路径（#88）：refs 完整时只重试注册，不重跑
// Provision/WaitReady。容器锁由调用方持有。活体证明：runtime 在 pod 内应答
// 即蕴含 Service 存在、Pod 调度与进程健康——注册成功即足证，无需额外探测。
func (c *Creator) RetryRegister(ctx context.Context, container storage.Container) {
	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	err := c.runtime.Register(regCtx, container.ID, refsFromStoredOrID(container, c.namespace()))
	cancel()
	if err != nil {
		c.logger.Debug("轻路径注册未成功（下轮重试）", "container", container.ID, "err", err)
		return
	}
	recovered, err := c.store.ConditionalRecover(ctx, container.ID)
	if err != nil {
		c.logger.Error("conditional recover", "container", container.ID, "err", err)
		return
	}
	if !recovered {
		unregCtx, unregCancel := context.WithTimeout(context.Background(), registerTimeout)
		_ = c.runtime.Unregister(unregCtx, container.ID)
		unregCancel()
		c.audit("container.register.abandoned", "container:"+container.ID, map[string]any{"reason": "state_superseded"})
		return
	}
	c.clearFailureAudit(container.ID)
	c.audit("container.register.recovered", "container:"+container.ID, map[string]any{"status": "running", "path": "light"})
}

// workerSpec 是 provision 与 reconcile 的共同期望态入口（#111）：绑定
// catalog profile 的容器在此渲染出 profile 驱动的 model-catalog.json，
// 两条链天然对同一期望态收敛。profile 读取/渲染失败显式返回错误（fail-closed，
// 不静默回落 baseline catalog——否则集群侧与 DB 期望态各执一词）。
func (c *Creator) workerSpec(ctx context.Context, container storage.Container) (k8s.WorkerSpec, error) {
	resources, err := storage.ParseResourceSpec([]byte(container.ResourcesJSON))
	if err != nil {
		c.logger.Error("decode stored worker resources", "container", container.ID, "err", err)
		resources = storage.ResourceSpec{}
	}
	projection := k8s.DefaultConfigProjection()
	projection.DesiredConfigJSON = container.ConfigJSON
	if container.CatalogProfileID != "" {
		profile, err := c.store.GetCatalogProfile(ctx, container.CatalogProfileID)
		if err != nil {
			return k8s.WorkerSpec{}, fmt.Errorf("load catalog profile %s: %w", container.CatalogProfileID, err)
		}
		// Create 时已校验 framework 匹配，但 profile 此后可被 update 改 framework；
		// 渲染前再校验，防跨 framework 投影（codex 条目格式套 pi profile）。
		if profile.Framework != container.Framework {
			return k8s.WorkerSpec{}, fmt.Errorf("catalog profile %s framework %q 与容器 %q 不符: %w", profile.ID, profile.Framework, container.Framework, storage.ErrConflict)
		}
		entries, err := k8s.ParseCatalogEntries(profile.DataJSON)
		if err != nil {
			return k8s.WorkerSpec{}, fmt.Errorf("catalog profile %s: %w", profile.ID, err)
		}
		rendered, err := k8s.RenderModelCatalog(k8s.DefaultConfigProjection().ModelCatalogJSON, entries)
		if err != nil {
			return k8s.WorkerSpec{}, fmt.Errorf("render model catalog from profile %s: %w", profile.ID, err)
		}
		projection.ModelCatalogJSON = rendered
	}
	// paseo hostnames 白名单派生（#127）：启用暴露面时 daemon 的 DNS
	// rebinding 白名单必须含 ctr-<hex12>.<域>——vhost 透传 Host，白名单
	// 不在列 daemon 即拒收（供给链断点，issue 审查项）。首启语义：config.json
	// 仅在 PVC 不存在时初始化，存量容器不回写（发布说明提示）。
	if c.cfg != nil && c.cfg.PaseoExposureEnabled {
		if err := derivePaseoHostnames(&projection, container.ID, c.cfg.PaseoDomainSuffix); err != nil {
			return k8s.WorkerSpec{}, fmt.Errorf("paseo hostnames: %w", err)
		}
	}
	secretName := "happy-secrets"
	repository, tag := "ghcr.io/lorelum/agent-platform/codex-worker", ""
	namespace := "agents"
	if c.cfg != nil {
		secretName = c.cfg.WorkerSecretName
		repository, tag = c.cfg.WorkerImageRepository, c.cfg.WorkerImageTag
		namespace = c.cfg.K8sNamespace
	}
	return k8s.WorkerSpec{
		ContainerID: container.ID, Name: container.Name, Framework: container.Framework, Namespace: namespace,
		Image: k8s.ImageSpec{Repository: repository, Tag: tag},
		Resources: k8s.ResourceSpec{
			Requests: k8s.ResourceValues{CPU: resources.Requests.CPU, Memory: resources.Requests.Memory},
			Limits:   k8s.ResourceValues{CPU: resources.Limits.CPU, Memory: resources.Limits.Memory},
		},
		Config: projection,
		SecretRefs: []k8s.SecretRef{
			{EnvVar: "CODEX_WS_TOKEN", SecretName: secretName, Key: "codex-ws-token"},
			{EnvVar: "PASEO_PASSWORD", SecretName: secretName, Key: "paseo-password"},
		},
		// replicas 期望由状态推导（#117，不加列）：released ⇒ 0（停算力保对象），
		// 其余 ⇒ 1——provision/reconcile/激活链三路共用本入口即收敛。reconcile
		// 的 Replicas 对拍据此防 drift：CAS 先行改状态，本推导随后生效。
		Replicas: replicasForStatus(container.Status),
	}, nil
}

// replicasForStatus 期望副本数推导：released=0，其余（creating/running/failed/
// deleting 兜底）=1——deleting 由 Purge 链删对象，副本期望无关紧要但保持 1
// 防误置 0 引发无关对拍。
func replicasForStatus(status string) *int32 {
	if status == "released" {
		zero := int32(0)
		return &zero
	}
	one := int32(1)
	return &one
}

// transitionWhitelist 容器状态机白名单（#117）：非法迁移拒绝（迟到事件、
// 竞态写路径防串态）。CAS 类迁移（ConditionalRecover/Release/Wake 的
// SQL WHERE 即守卫）语义同本表；无条件写（SetContainerStatus 系）经
// setStatusGuarded 强制走本表——新写点绕过守卫会在迁移语义上失守。
var transitionWhitelist = map[string]map[string]bool{
	"creating": {"running": true, "failed": true},
	"running":  {"released": true, "failed": true},
	"failed":   {"creating": true, "released": true},
	"released": {"running": true, "deleting": true},
}

// transitionAllowed 白名单判定；自环 = 幂等重写放行（wake 路径 CAS 先置
// running，重供给完成后再写一次 running）；未知状态（未来词汇）一律拒绝
//（fail-closed）。
func transitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	allowed, ok := transitionWhitelist[from]
	return ok && allowed[to]
}

// setStatusGuarded 白名单守卫的状态直写（ADR 0006 决策 1）：from 取锁内
// 确认过的容器快照状态；非法迁移 typed error 不入库。
func (c *Creator) setStatusGuarded(ctx context.Context, id, from, to string) error {
	if !transitionAllowed(from, to) {
		return fmt.Errorf("%w: 非法状态迁移 %s → %s（白名单拒绝，未写入）", storage.ErrConflict, from, to)
	}
	return c.store.SetContainerStatus(ctx, id, to)
}

// ActivitySnapshot 保守活动快照（#117，两字段——机制不存在的维度不进数据
// 模型，M4 接 SSE/Action 时字段才出现）：Turns nil = unknown（agent/status
// activeTurnCount 为 null 或通道不可查询）；ChannelState 为 IPC 通道五态
// （unregistered/connecting/healthy/reconnecting/unavailable）。
type ActivitySnapshot struct {
	Turns        *int   `json:"turns"`
	ChannelState string `json:"channelState"`
}

// ActivitySource 活动快照提供方（#88 TokenSource 同款 consumer 接口模式：
// lifecycle 不 import internal/runtime；main 以适配器装配真实实现，测试注入 fake）。
type ActivitySource interface {
	ActivitySnapshot(ctx context.Context, containerID string) (ActivitySnapshot, error)
}

// Idle 判断快照是否全闲（保守）：任一字段 unknown / 非健康即不闲——
// unknown ≠ 已知无活动，不得默认为空（issue #117 拍板）。
func (s ActivitySnapshot) Idle() (idle bool, blockedField string) {
	if s.Turns == nil {
		return false, "turns"
	}
	if s.ChannelState != "healthy" {
		return false, "channelState"
	}
	return *s.Turns == 0, ""
}

// Release 释放（#117 重定义：停算力保对象）：Unregister → ConditionalRelease
// CAS（先）→ Scale 0（后）。顺序硬约束——CAS 前的 60s reconcile 窗口会按旧
// 状态期望（replicas=1）把 0 副本修回（仓库第五起 drift 预防位）。CAS 成功
// 后链中断由 reconcile 按 released⇒0 自愈。幂等：已 released 直接成功。
func (c *Creator) Release(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status == "released" {
		return nil
	}
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	unregCtx, cancel := context.WithTimeout(context.Background(), registerTimeout)
	err = c.runtime.Unregister(unregCtx, id)
	cancel()
	if err != nil {
		return err
	}
	// CAS（先）：creating 等不可释状态在此被拒，DB 期望态先切换
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), writeTimeout)
	ok, err := c.store.ConditionalRelease(releaseCtx, id)
	releaseCancel()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: 容器状态 %q 不可释放（仅 running/failed）", storage.ErrConflict, container.Status)
	}
	c.audit("container.transition", "container:"+id, map[string]any{"from": container.Status, "to": "released"})
	refs := refsFromStoredOrID(container, c.namespace())
	scaleCtx, scaleCancel := context.WithTimeout(context.Background(), activateOpTimeout)
	err = c.operator.Scale(scaleCtx, refs, 0)
	scaleCancel()
	if err != nil {
		// 期望态已 released，失败不回滚——reconcile 下一轮按 released⇒0 收敛
		c.logger.Error("release scale 0 失败（reconcile 将收敛）", "container", id, "err", err)
	}
	c.clearFailureAudit(id)
	c.audit("container.release", "container:"+id, map[string]any{"status": "released", "replicas": 0})
	return nil
}

// Restart 重启 running 容器：annotation 触发 Deployment 滚动重建（PVC 与
// 对象全保留），状态保持 running——**非状态迁移**，不经 transitionWhitelist、
// 不写 DB 期望态。收敛场景：激活链断在 ConfigMap patch 后、Restart 前时，
// 期望配置已写入但 pod 仍是旧的，人工 restart 让其生效。非 running 拒绝
//（ErrConflict → 409 INVALID_STATE）：released 的恢复入口是 session start
// 唤醒（语义不合并），creating/deleting 各有自己的收敛路径。
func (c *Creator) Restart(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status != "running" {
		return fmt.Errorf("%w: 容器状态 %q，仅 running 可重启", storage.ErrConflict, container.Status)
	}
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	refs := refsFromStoredOrID(container, c.namespace())
	restartCtx, restartCancel := context.WithTimeout(ctx, activateOpTimeout)
	err = c.operator.Restart(restartCtx, refs)
	restartCancel()
	if err != nil {
		return err
	}
	c.audit("container.restart", "container:"+id, map[string]any{"status": "running", "mode": "rolling-rebuild"})
	return nil
}

// Wake 唤醒（#117）：released → running 并恢复算力。CAS（先）→ 复用 provision
// 重路径（Provision 幂等 create-or-update——此时 workerSpec 已推导 replicas=1
// 即 Scale 1；内含 WaitReady → Register → running，失败走 fail(runtime_unavailable)
// → #88 轻路径 60s 重试自愈）。任何一步失败不回滚 running：reconcile 按
// running⇒1 兜底拉起 pod。同步语义：等待为链路各段上限之和（provision 120s
// + WaitReady 300s + Register 60s，最坏串行 ~8min）。
func (c *Creator) Wake(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	switch container.Status {
	case "running":
		return nil // 幂等：已唤醒（并发会话触发）
	case "released":
	default:
		return fmt.Errorf("%w: 容器状态 %q，仅 released 可唤醒", storage.ErrConflict, container.Status)
	}
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	wakeCtx, wakeCancel := context.WithTimeout(context.Background(), writeTimeout)
	ok, err := c.store.ConditionalWake(wakeCtx, id)
	wakeCancel()
	if err != nil {
		return err
	}
	if !ok {
		// 并发唤醒抢先：对已 running 视为成功，其余（deleting 抢先）冲突
		latestCtx, latestCancel := context.WithTimeout(context.Background(), writeTimeout)
		latest, latestErr := c.store.GetContainer(latestCtx, id)
		latestCancel()
		if latestErr == nil && latest.Status == "running" {
			return nil
		}
		return fmt.Errorf("%w: 唤醒竞态失败（状态已变化）", storage.ErrConflict)
	}
	c.audit("container.transition", "container:"+id, map[string]any{"from": "released", "to": "running", "via": "wake"})
	latest := container
	latest.Status = "running"
	c.provisionLockedWithContext(ctx, latest)
	// provision 链内已置 running / failed(runtime_unavailable 走轻路径自愈)；
	// 上抛当前状态供调用方判断
	statusCtx, statusCancel := context.WithTimeout(context.Background(), writeTimeout)
	after, err := c.store.GetContainer(statusCtx, id)
	statusCancel()
	if err != nil {
		return err
	}
	if after.Status == "running" {
		return nil
	}
	return fmt.Errorf("wake: 容器状态 %q（原因 %q，将由重试循环收敛）", after.Status, after.FailureReason)
}

// Purge 真删除（#117 deleting 路径；ADR 0013 起真删行）：released →
// deleting → 删全部对象含 PVC×3 与 owned Secret（两阶段归属校验）→ 单事务
// 先删关联 sessions 再删 containers 行（名字/幂等键随之释放；audit_logs 无
// FK，历史审计完整）。deleting 为瞬态——仅执行中/失败残留可见，重入幂等
// 补完 DB 收尾（对象在首次执行已删净）。
func (c *Creator) Purge(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status == "deleting" {
		// 幂等重入（ADR 0013）：deleting 仅在 DeleteWithPVCs 成功后写入，
		// 对象已删净，补完 DB 收尾即完成
		return c.finishPurge(id)
	}
	if container.Status != "released" {
		return fmt.Errorf("%w: 容器状态 %q，需先 release（真删除仅接受 released）", storage.ErrConflict, container.Status)
	}
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	unregCtx, cancel := context.WithTimeout(context.Background(), registerTimeout)
	_ = c.runtime.Unregister(unregCtx, id) // 幂等：released 路径已注销，此处兜底
	cancel()
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), provisionTimeout)
	err = c.operator.DeleteWithPVCs(deleteCtx, refsFromStoredOrID(container, c.namespace()))
	deleteCancel()
	if err != nil {
		return err
	}
	statusCtx, statusCancel := context.WithTimeout(context.Background(), writeTimeout)
	err = c.setStatusGuarded(statusCtx, id, container.Status, "deleting")
	statusCancel()
	if err != nil {
		return err
	}
	c.audit("container.transition", "container:"+id, map[string]any{"from": "released", "to": "deleting"})
	return c.finishPurge(id)
}

// finishPurge 真删行收尾（ADR 0013）：单事务删容器行与关联 sessions，成功后
// 记完成审计。失败窗口重入幂等——行已删时 Purge 入口 GetContainer 先行返回
// ErrNotFound（HTTP 404），不会重复走到这里。与 Purge 其余清理写一致用
// Background 派生 ctx：客户端断连不阻断收尾（残留行由重入补完）。
func (c *Creator) finishPurge(id string) error {
	delCtx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.DeleteContainerWithSessions(delCtx, id); err != nil {
		return err
	}
	c.audit("container.purge.completed", "container:"+id, nil)
	return nil
}

func (c *Creator) writeRefs(id string, refs storage.K8sRefs) error {
	return c.writeRefsWithContext(context.Background(), id, refs)
}

func (c *Creator) writeRefsWithContext(parent context.Context, id string, refs storage.K8sRefs) error {
	ctx, cancel := context.WithTimeout(parent, writeTimeout)
	defer cancel()
	return c.store.SetK8sRefs(ctx, id, refs)
}

func (c *Creator) fail(id, stage string, cause error) {
	reason := failureReasonFor(stage, cause)
	readCtx, readCancel := context.WithTimeout(context.Background(), writeTimeout)
	previous, readErr := c.store.GetContainer(readCtx, id)
	readCancel()
	writeCtx, writeCancel := context.WithTimeout(context.Background(), writeTimeout)
	writeErr := c.store.SetContainerFailure(writeCtx, id, reason)
	writeCancel()
	if writeErr != nil {
		c.logger.Error("mark container failed", "container", id, "reason", reason, "cause", cause, "err", writeErr)
	} else {
		c.logger.Error("container provisioning failed", "container", id, "reason", reason, "err", cause)
	}
	shouldAudit := readErr != nil || previous.Status != "failed" || previous.FailureReason != reason
	c.failureMu.Lock()
	if c.failureAuditSeen[id] == reason {
		shouldAudit = false
	}
	if writeErr == nil {
		c.failureAuditSeen[id] = reason
	}
	c.failureMu.Unlock()
	if shouldAudit {
		c.audit("container.create.failed", "container:"+id, map[string]any{"stage": stage, "reason": reason})
	}
}

func (c *Creator) clearFailureAudit(id string) {
	c.failureMu.Lock()
	delete(c.failureAuditSeen, id)
	c.failureMu.Unlock()
}

func failureReasonFor(stage string, cause error) string {
	switch {
	case errors.Is(cause, k8s.ErrImagePullBackoff):
		return storage.FailureReasonImagePullBackoff
	case errors.Is(cause, k8s.ErrQuotaExceeded):
		return storage.FailureReasonQuotaExceeded
	case errors.Is(cause, k8s.ErrPVCConflict):
		return storage.FailureReasonPVCConflict
	case errors.Is(cause, k8s.ErrSpecDrift):
		return storage.FailureReasonSpecDrift
	case errors.Is(cause, k8s.ErrObjectNotFound):
		return storage.FailureReasonObjectMissing
	case errors.Is(cause, ErrRuntimeUnavailable):
		return storage.FailureReasonRuntimeUnavailable
	case stage == "ready" && errors.Is(cause, context.DeadlineExceeded):
		return storage.FailureReasonReadyTimeout
	default:
		return storage.FailureReasonProvisionFailed
	}
}

func (c *Creator) audit(action, target string, detail any) {
	raw, err := json.Marshal(detail)
	if err != nil {
		c.logger.Error("marshal lifecycle audit", "action", action, "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.AppendAuditLog(ctx, &storage.AuditLog{ID: "audit-" + newAuditID(), Who: "admin", Action: action, Target: target, DetailJSON: string(raw)}); err != nil {
		c.logger.Error("write lifecycle audit", "action", action, "err", err)
	}
}

func defaultResourcesJSON() string {
	return fmt.Sprintf(`{"requests":{"cpu":%q,"memory":%q},"limits":{"cpu":%q,"memory":%q}}`, DefaultCPURequest, DefaultMemoryRequest, DefaultCPULimit, DefaultMemoryLimit)
}

// sha256Hex 内容 hash（hex 小写）。CM data 值与 pod 内挂载文件字节一致
//（renderConfigMap 四键原样透传 + ConfigMap 卷挂载 verbatim 写入），CP 侧
// 渲染串与 TS 侧文件 hash 可比（#174 生效闭环判据）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// containerIDHexRe CP 生成形态的容器 ID：ctr- + 12 位小写 hex（newContainerID
// 的 6 随机字节）。paseo hostname 派生与 vhost 分发的 hex12 共用此形态——
// 12 位 hex 与 zone 内任何显式 DNS 记录结构性不撞。
var containerIDHexRe = regexp.MustCompile(`^ctr-([0-9a-f]{12})$`)

// PaseoHostnamePrefix 对外 hostname 前缀：ctr-<hex12>——与容器 ID、k8s 对象名
// 三合一（DNS label 不得以数字开头，裸 hex12 有 10/16 概率非法，须字母前缀
// 锚点）。<suffix> 由 config 注入（迁移后 = 集群私有域 *.agent.internal.…，
// ADR 0015）。vhost 分发正则与本派生共用此前缀（internal/http 引用，
// 防两处漂移）。
const PaseoHostnamePrefix = "ctr-"

// derivePaseoHostnames 启用暴露面时把 paseo-config.json 的 daemon.hostnames
// 替换为 [localhost, ctr-<hex12>.<suffix>]（map 往返保留其他键；替换而非
// 追加——默认模板的历史值不残留）。采用名形态容器（如 baseline 遗留
// codex-worker-1，非 ctr-hex12）不派生（fail-soft：该形态不参与新暴露面）。
func derivePaseoHostnames(p *k8s.ConfigProjection, containerID, domainSuffix string) error {
	m := containerIDHexRe.FindStringSubmatch(containerID)
	if m == nil {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(p.PaseoConfigJSON), &doc); err != nil {
		return fmt.Errorf("parse paseo-config.json: %w", err)
	}
	daemon, ok := doc["daemon"].(map[string]any)
	if !ok {
		return fmt.Errorf("paseo-config.json 缺 daemon 对象（形态意外，fail-closed 不静默跳过）")
	}
	daemon["hostnames"] = []string{"localhost", PaseoHostnamePrefix + m[1] + "." + domainSuffix}
	out, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal paseo-config.json: %w", err)
	}
	p.PaseoConfigJSON = string(out)
	return nil
}

func newContainerID() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate container id: %w", err)
	}
	return "ctr-" + hex.EncodeToString(raw[:]), nil
}

var auditSequence atomic.Uint64

func newAuditID() string { return fmt.Sprintf("%d-%d", time.Now().UnixNano(), auditSequence.Add(1)) }

func storageRefsFromK8s(refs k8s.ObjectRefs, complete bool) storage.K8sRefs {
	out := storage.K8sRefs{Deployment: refs.Deployment, Service: refs.Service, ConfigMap: refs.ConfigMap, PVCs: append([]string(nil), refs.PVCs...), Complete: complete, Source: "provisioned"}
	if refs.Secret != "" {
		out.SecretRefs = []string{refs.Secret}
	}
	return out
}

func refsFromStoredOrID(container storage.Container, namespace string) k8s.ObjectRefs {
	refs := k8s.ObjectRefs{
		Namespace: namespace, ContainerID: container.ID, Deployment: container.ID, Service: container.ID, ConfigMap: container.ID + "-config",
		PVCs:   []string{container.ID + "-workspace", container.ID + "-codex", container.ID + "-paseo"},
		Secret: k8s.IPCSecretName(container.ID),
	}
	var stored storage.K8sRefs
	if container.K8sRefsJSON == "" || json.Unmarshal([]byte(container.K8sRefsJSON), &stored) != nil {
		return refs
	}
	if stored.Deployment != "" {
		refs.Deployment = stored.Deployment
	}
	if stored.Service != "" {
		refs.Service = stored.Service
	}
	if stored.ConfigMap != "" {
		refs.ConfigMap = stored.ConfigMap
	}
	if len(stored.PVCs) == len(refs.PVCs) {
		refs.PVCs = append([]string(nil), stored.PVCs...)
	}
	if len(stored.SecretRefs) > 0 && stored.SecretRefs[0] != "" {
		refs.Secret = stored.SecretRefs[0]
	}
	return refs
}
