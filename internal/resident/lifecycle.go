// Package resident 负责容器供给的最小编排。
//
// 创建链路由本包统一串联 storage、k8s WorkerOperator 与 runtime 注册器；
// client-go 类型只停留在 internal/k8s。reconcile（repair-only）、手动释放
// 与 IPC 部署化（TCP transport）均已落地（ADR 0005/0006）。
package resident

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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/agents/omp"
	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/githubconfig"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/ompconfig"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerimage"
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
	// File projection 120s + native operations 110s + connection/IPC overhead.
	reloadTimeout = 260 * time.Second
)

// RuntimeRegistrar 是部署态 runtime 连接管理器的窄接口。M2-d 提供真实实现；
// b2 在此之前使用显式失败的 unavailable 实现，禁止用恒成功 noop 制造虚假 running。
type RuntimeRegistrar interface {
	Register(context.Context, string, k8s.ObjectRefs) error
	// Attach 登记连接意图：handle 缺失则启动后台连接，立即返回、不等待健康；
	// created 报告本次是否新建。无远程通道的实现显式返回 ErrRuntimeUnavailable。
	Attach(containerID string, refs k8s.ObjectRefs) (created bool, err error)
	Unregister(context.Context, string) error
}

type unavailableRuntimeRegistrar struct{}

func NewUnavailableRuntimeRegistrar() RuntimeRegistrar { return unavailableRuntimeRegistrar{} }
func (unavailableRuntimeRegistrar) Register(context.Context, string, k8s.ObjectRefs) error {
	return ErrRuntimeUnavailable
}
func (unavailableRuntimeRegistrar) Attach(string, k8s.ObjectRefs) (bool, error) {
	return false, ErrRuntimeUnavailable
}
func (unavailableRuntimeRegistrar) Unregister(context.Context, string) error {
	return ErrRuntimeUnavailable
}

type ReadyWaiter interface {
	WaitReady(context.Context, k8s.ObjectRefs) error
}

// CatalogReloader confirms Codex catalog visibility through Paseo in the existing Pod.
// Missing or incompatible workers return errors, never permission to rebuild.
type CatalogReloader interface {
	// ReloadCatalog reports file, provider directory and individual native reload outcomes.
	ReloadCatalog(ctx context.Context, containerID, catalogSHA256 string) (*codex.CatalogActivation, error)
}

// OMPConfigReloader confirms OMP files and reloads only targeted native sessions.
type OMPConfigReloader interface {
	ReloadConfig(ctx context.Context, containerID, configSHA256, modelsSHA256 string) (*omp.Activation, error)
}

// CreateRequest 是 HTTP 层解码后的创建请求。JSON 原文由调用方先规范化并
// 计算 request hash，lifecycle 不接触 HTTP 类型。
type CreateRequest struct {
	Name              string
	Framework         string
	Agents            []string
	OMPConfigID       string
	ResourcesJSON     string
	ConfigJSON        string
	CatalogProfileID  string
	IdempotencyKey    string
	RequestHash       string
	SkillTemplateID   string
	SkillConfirmation string
	GitHubConfigID    string
	Instructions      []InstructionSelection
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

func (l *containerOperationLocks) acquire(id string) *containerOperationLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	op := l.locks[id]
	if op == nil {
		op = &containerOperationLock{}
		l.locks[id] = op
	}
	op.refs++
	return op
}

func (l *containerOperationLocks) release(id string, op *containerOperationLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	op.refs--
	if op.refs == 0 && l.locks[id] == op {
		delete(l.locks, id)
	}
}

func (l *containerOperationLocks) unlockFunc(id string, op *containerOperationLock) func() {
	return func() {
		op.mu.Unlock()
		l.release(id, op)
	}
}

// lock serializes operations for one container only. Long-running Kubernetes
// calls for different containers must remain independent.
func (l *containerOperationLocks) lock(id string) func() {
	op := l.acquire(id)
	op.mu.Lock()
	return l.unlockFunc(id, op)
}

// Creator 是容器资源生命周期编排器。
type Creator struct {
	store       *storage.Store
	operator    k8s.WorkerOperator
	waiter      ReadyWaiter
	runtime     RuntimeRegistrar
	reloader    CatalogReloader
	omp         *ompconfig.Service
	ompReloader OMPConfigReloader
	skills      SkillsRuntime
	github      *githubconfig.Service
	cfg         *config.Config
	logger      *slog.Logger
	ops         containerOperationLocks
	// createMu serializes creation acceptance so an Idempotency-Key replay is
	// resolved before any OMP Secret copy (never mutating accepted content).
	createMu sync.Mutex

	failureMu        sync.Mutex
	failureAuditSeen map[string]string
}

// SetCatalogReloader installs the Pod-local activation path; absence never permits a rebuild.
func (c *Creator) SetCatalogReloader(r CatalogReloader) { c.reloader = r }

// SetOMPConfigService installs shared OMP profile + credential resolution.
func (c *Creator) SetOMPConfigService(service *ompconfig.Service) { c.omp = service }

// SetOMPConfigReloader installs the Pod-local OMP apply/reload path.
func (c *Creator) SetOMPConfigReloader(r OMPConfigReloader) { c.ompReloader = r }

func (c *Creator) SetGitHubConfigService(service *githubconfig.Service) { c.github = service }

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
	if req.IdempotencyKey != "" {
		existing, err := c.store.GetContainerByIdempotencyKey(ctx, req.IdempotencyKey)
		if err == nil {
			if existing.CreateRequestHash != req.RequestHash {
				return storage.Container{}, false, fmt.Errorf("idempotency key reused: %w", storage.ErrConflict)
			}
			return existing, true, nil
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return storage.Container{}, false, err
		}
	}
	if c.operator == nil || c.waiter == nil {
		return storage.Container{}, false, ErrOperatorUnavailable
	}
	if req.Name == "" || len(req.Name) > 256 {
		return storage.Container{}, false, fmt.Errorf("invalid container name: %w", storage.ErrInvalid)
	}
	agents, framework, err := resolveResidentAgents(req.Agents, req.Framework)
	if err != nil {
		return storage.Container{}, false, err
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
		if !containsAgent(agents, codex.Framework) {
			return storage.Container{}, false, fmt.Errorf("catalog profile requires the codex agent: %w", storage.ErrInvalid)
		}
		profile, err := c.store.GetCatalogProfile(ctx, req.CatalogProfileID)
		if err != nil {
			return storage.Container{}, false, err
		}
		// 渲染级校验前移（#111 / review #112 F1 全深度）：坏 data_json 在绑定
		// 时即拒绝，不留到 provision/reconcile 才爆。
		if err := validateCatalogProfile(codex.Framework, profile); err != nil {
			return storage.Container{}, false, err
		}
	}
	c.createMu.Lock()
	defer c.createMu.Unlock()
	if req.IdempotencyKey != "" {
		// Re-check under the acceptance lock: a concurrent identical submission
		// must replay before this call copies any credential material.
		if existing, err := c.store.GetContainerByIdempotencyKey(ctx, req.IdempotencyKey); err == nil {
			if existing.CreateRequestHash != req.RequestHash {
				return storage.Container{}, false, fmt.Errorf("idempotency key reused: %w", storage.ErrConflict)
			}
			return existing, true, nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return storage.Container{}, false, err
		}
	}
	if req.GitHubConfigID != "" {
		if c.github == nil {
			return storage.Container{}, false, githubconfig.ErrUnavailable
		}
		if _, err := c.github.Resolve(ctx, req.GitHubConfigID); err != nil {
			return storage.Container{}, false, err
		}
	}
	var ompSnapshot ompconfig.Snapshot
	var ompInput *storage.AppliedOMPInput
	if containsAgent(agents, omp.Framework) {
		if strings.TrimSpace(req.OMPConfigID) == "" {
			return storage.Container{}, false, fmt.Errorf("agents includes OMP but ompConfigId is missing: %w", storage.ErrInvalid)
		}
		if c.omp == nil {
			return storage.Container{}, false, ompconfig.ErrSecretsUnavailable
		}
		ompSnapshot, err = c.omp.Resolve(ctx, req.OMPConfigID)
		if err != nil {
			return storage.Container{}, false, err
		}
		ompInput = appliedInputOf(ompSnapshot)
	} else if strings.TrimSpace(req.OMPConfigID) != "" {
		return storage.Container{}, false, fmt.Errorf("ompConfigId supplied without the OMP agent: %w", storage.ErrInvalid)
	}
	initialInstructions, err := c.prepareInitialInstructions(ctx, req.Instructions, agents)
	if err != nil {
		return storage.Container{}, false, err
	}

	var created storage.Container
	var replay bool
	for attempt := 0; attempt < 2; attempt++ {
		id, genErr := newContainerID()
		if genErr != nil {
			return storage.Container{}, false, genErr
		}
		var secretCreated bool
		if ompInput != nil {
			secretCreated, err = c.omp.EnsureInstanceModels(ctx, id, ompSnapshot.RealModelsYAML)
			if err != nil {
				return storage.Container{}, false, err
			}
		}
		initialSkills, initialErr := c.prepareInitialSkills(ctx, req.SkillTemplateID, req.SkillConfirmation)
		if initialErr != nil {
			if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
				return storage.Container{}, false, errors.Join(initialErr, cleanupErr)
			}
			return storage.Container{}, false, initialErr
		}
		container := &storage.Container{ID: id, Name: req.Name, Framework: framework, Status: "creating", ResourcesJSON: req.ResourcesJSON, ConfigJSON: req.ConfigJSON, CatalogProfileID: req.CatalogProfileID, DesiredRevision: 0, ResidentAgents: agents, OMPConfig: ompInput}
		container.InitialSkills = initialSkills
		container.GitHubConfigID = req.GitHubConfigID
		container.InitialInstructions = initialInstructions
		created, replay, err = c.store.CreateContainerIdempotent(ctx, container, req.IdempotencyKey, req.RequestHash, c.maxContainers())
		if err == nil || replay {
			if replay {
				if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
					return storage.Container{}, replay, cleanupErr
				}
			}
			break
		}
		if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
			return storage.Container{}, false, errors.Join(err, cleanupErr)
		}
		// 只有确认生成的 ID 已被占用时才重试；name/idempotency 冲突不能靠换 ID 解决。
		if !errors.Is(err, storage.ErrConflict) {
			return storage.Container{}, false, err
		}
		if _, lookupErr := c.store.GetContainer(ctx, id); !errors.Is(lookupErr, storage.ErrNotFound) && attempt == 0 {
			continue
		}
		return storage.Container{}, false, err
	}
	if err != nil {
		return storage.Container{}, false, err
	}
	if replay {
		return created, true, nil
	}
	c.audit("container.create.accepted", "container:"+created.ID, map[string]any{"request_hash": req.RequestHash, "agents": agents})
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
	current, err := c.store.GetContainer(context.Background(), container.ID)
	if err != nil {
		c.logger.Error("reload accepted container", "container", container.ID, "err", err)
		return
	}
	if current.Status != "creating" {
		return
	}
	c.provisionLocked(current)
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
	var refs k8s.ObjectRefs
	if spec.ExistingRefs != nil {
		// Retained-resource recovery: NEVER downgrade the persisted identity or create PVCs.
		refs, err = c.operator.Resume(ctx, spec, *spec.ExistingRefs)
	} else {
		refs, err = c.operator.Provision(ctx, spec)
		if parent.Err() != nil {
			return
		}
		storageRefs := storageRefsFromK8s(refs, false)
		if writeErr := c.writeRefsWithContext(parent, container.ID, storageRefs); writeErr != nil {
			c.logger.Error("write partial Kubernetes refs", "container", container.ID, "err", writeErr)
		}
		if err == nil {
			storageRefs.Complete = true
			if writeErr := c.writeRefsWithContext(parent, container.ID, storageRefs); writeErr != nil {
				c.fail(container.ID, "refs", writeErr)
				return
			}
		}
	}
	if parent.Err() != nil {
		return
	}
	if err != nil {
		c.fail(container.ID, "provision", err)
		return
	}
	if err := c.store.SettleWorkerContent(parent, container.ID); err != nil {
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
	c.checkInitialSkills(parent, container.ID)
	c.checkInitialInstructions(parent, container.ID)
}

// ActivateCatalogProfile asynchronously applies the desired Codex catalog in this Pod.
// File delivery, directory confirmation and native reload are separate evidence.
// Failures preserve the Pod; explicit rebuild remains a separate operation.
func (c *Creator) ActivateCatalogProfile(ctx context.Context, containerID, profileID, operationID string) error {
	if c.store == nil {
		return errors.New("lifecycle: nil storage")
	}
	if c.operator == nil {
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
	if err := validateCatalogProfile(container.Framework, profile); err != nil {
		return err
	}
	c.audit("container.catalog.accepted", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID})
	go func() {
		// 后台链不受请求生命周期约束；容器锁把链与 provision/reconcile 串行。
		if err := c.activateCatalogProfileChain(containerID, profileID, operationID); err != nil {
			c.logger.Error("catalog activation failed", "container", containerID, "profile", profileID, "err", err)
			c.audit("container.catalog.failed", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID, "err": err.Error(), "unknown": errors.Is(err, codex.ErrActivationUnknown)})
		}
	}()
	return nil
}

func (c *Creator) activateCatalogProfileChain(containerID, profileID, operationID string) error {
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
	if err := validateCatalogProfile(container.Framework, profile); err != nil {
		return err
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
	opCtx, opCancel := context.WithTimeout(ctx, activateOpTimeout)
	_, err = c.operator.ReconcileConfig(opCtx, spec)
	opCancel()
	if err != nil {
		return fmt.Errorf("reconcile configmap: %w", err)
	}
	if c.reloader == nil {
		return fmt.Errorf("catalog configuration delivered; activation unavailable; Pod preserved")
	}
	reloadCtx, reloadCancel := context.WithTimeout(ctx, reloadTimeout)
	defer reloadCancel()
	result, err := c.reloader.ReloadCatalog(reloadCtx, containerID, sha256Hex(spec.Config.ModelCatalogJSON))
	if err != nil {
		return fmt.Errorf("%w; Pod preserved: %w", codex.ErrActivationUnknown, err)
	}
	c.audit("container.catalog.activated", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID, "result": result})
	return nil
}

// RetryRegister 注册恢复轻路径（#88）：refs 完整时只重试注册，不重跑
// Provision/WaitReady；先核验/恢复保留资源，不创建数据卷。容器锁由调用方持有。
// 活体证明：runtime 在 pod 内应答
// 即蕴含 Service 存在、Pod 调度与进程健康——注册成功即足证，无需额外探测。
func (c *Creator) RetryRegister(ctx context.Context, container storage.Container) {
	if container.Status != "failed" || container.FailureReason != storage.FailureReasonRuntimeUnavailable {
		return
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		c.fail(container.ID, "spec", err)
		return
	}
	if spec.ExistingRefs == nil {
		c.fail(container.ID, "refs", fmt.Errorf("%w: retry requires retained references", k8s.ErrSpecDrift))
		return
	}
	checkCtx, checkCancel := context.WithTimeout(ctx, provisionTimeout)
	_, err = c.operator.Resume(checkCtx, spec, *spec.ExistingRefs)
	checkCancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.fail(container.ID, "provision", err)
		return
	}
	if err := c.store.SettleWorkerContent(ctx, container.ID); err != nil {
		c.logger.Error("settle content role", "container", container.ID, "err", err)
		return
	}
	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	err = c.runtime.Register(regCtx, container.ID, refsFromStoredOrID(container, c.namespace()))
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
	c.checkInitialSkills(ctx, container.ID)
	c.checkInitialInstructions(ctx, container.ID)
}

// workerSpec 是 provision 与 reconcile 的共同期望态入口（#111）：绑定
// catalog profile 的容器在此渲染出 profile 驱动的 model-catalog.json，
// 两条链天然对同一期望态收敛。profile 读取/渲染失败显式返回错误（fail-closed，
// 不静默回落 baseline catalog——否则集群侧与 DB 期望态各执一词）。
func (c *Creator) workerSpec(ctx context.Context, container storage.Container) (k8s.WorkerSpec, error) {
	var savedTarget storage.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &savedTarget); err != nil || savedTarget.Combination == nil {
		return k8s.WorkerSpec{}, fmt.Errorf("%w: resident requires fact collection and explicit maintenance switch", storage.ErrConflict)
	}
	if err := savedTarget.Combination.Validate(); err != nil {
		return k8s.WorkerSpec{}, err
	}
	image := savedTarget.Combination.Base
	agentImages := make(map[string]k8s.ImageSpec, len(savedTarget.Combination.Agents))
	for agent, ref := range savedTarget.Combination.Agents {
		agentImages[agent] = k8s.ImageSpec{Repository: ref.Repository, Tag: ref.Tag}
	}
	var err error
	var resources storage.ResourceSpec
	if container.ResourcesJSON != "" {
		resources, err = storage.ParseResourceSpec([]byte(container.ResourcesJSON))
		if err != nil {
			return k8s.WorkerSpec{}, fmt.Errorf("container %s resources: %w", container.ID, err)
		}
	}
	projection, err := c.preparedConfig(ctx, container, savedTarget.Combination.Agents)
	if err != nil {
		return k8s.WorkerSpec{}, err
	}
	secretName := "happy-secrets"
	namespace := "agents"
	if c.cfg != nil {
		secretName = c.cfg.WorkerSecretName
		namespace = c.cfg.K8sNamespace
	}
	// strict stored-refs interpretation for supply/reconcile/retry: Complete is
	// required before refs become a resume spec, malformed JSON fails closed.
	// Deployment/Service/ConfigMap/PVC names come only from stored fields rather
	// than defaults; the IPC Secret name is derived from the container ID. The
	// best-effort refsFromStoredOrID path below intentionally has different
	// semantics.
	var existingRefs *k8s.ObjectRefs
	if savedTarget.Complete {
		refs := k8s.ObjectRefs{Namespace: c.namespace(), ContainerID: container.ID, Deployment: savedTarget.Deployment, Service: savedTarget.Service, ConfigMap: savedTarget.ConfigMap, VolumeClaims: savedTarget.VolumeClaims, IdentitySecret: savedTarget.IdentitySecret, Secret: k8s.IPCSecretName(container.ID)}
		if len(savedTarget.SecretRefs) > 0 {
			refs.Secret = savedTarget.SecretRefs[0]
		}
		existingRefs = &refs
	}
	var ompProjection *k8s.OMPProjection
	if _, ok := agentImages[omp.Framework]; ok {
		applied, found, err := c.store.GetAppliedOMPConfig(ctx, container.ID)
		if err != nil {
			return k8s.WorkerSpec{}, err
		}
		if !found {
			return k8s.WorkerSpec{}, fmt.Errorf("%w: target includes OMP but no applied configuration snapshot exists", storage.ErrConflict)
		}
		ompProjection = &k8s.OMPProjection{ConfigYAML: applied.ConfigYAML, ConfigSHA256: applied.ConfigSHA256, ModelsSHA256: applied.ModelsSHA256}
	}
	selectedGitHub, err := c.store.ContainerGitHubConfig(ctx, container.ID)
	if err != nil {
		return k8s.WorkerSpec{}, err
	}
	githubSecret := ""
	if selectedGitHub != "" {
		profile, err := c.store.GetGitHubConfig(ctx, selectedGitHub)
		if err != nil {
			return k8s.WorkerSpec{}, err
		}
		githubSecret = profile.SecretName
	}
	return k8s.WorkerSpec{
		ExistingRefs: existingRefs,
		ContainerID:  container.ID, Name: container.Name, Framework: container.Framework, Namespace: namespace,
		Image:                k8s.ImageSpec{Repository: image.Repository, Tag: image.Tag},
		AgentImages:          agentImages,
		WorkerContent:        savedTarget.VolumeClaims["worker-content"] != "",
		WorkerContentPending: savedTarget.WorkerContentPending,
		GHVersion:            savedTarget.Combination.GHVersion,
		GitHubSecret:         githubSecret,
		Resources: k8s.ResourceSpec{
			Requests: k8s.ResourceValues{CPU: resources.Requests.CPU, Memory: resources.Requests.Memory},
			Limits:   k8s.ResourceValues{CPU: resources.Limits.CPU, Memory: resources.Limits.Memory},
		},
		Config: projection,
		OMP:    ompProjection,
		SecretRefs: []k8s.SecretRef{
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
	"released": {"creating": true, "deleting": true},
}

// transitionAllowed 白名单判定；自环 = 幂等重写放行（wake 路径 CAS 先置
// running，重供给完成后再写一次 running）；未知状态（未来词汇）一律拒绝
// （fail-closed）。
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
// （ErrConflict → 409 INVALID_STATE）：released 的恢复入口是独立 wake
// 操作（语义不合并），creating/deleting 各有自己的收敛路径。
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
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		return err
	}
	if _, err := c.operator.Reconcile(ctx, spec); err != nil {
		return err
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

// Purge 真删除（#117 deleting 路径；ADR 0013 起真删行）：released →
// deleting → 按固定角色删全部对象、数据 PVC 与 owned Secret（两阶段归属校验）→ 删除
// containers 行（名字/幂等键随之释放；audit_logs 无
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
	retained := refsFromStoredOrID(container, c.namespace())
	if len(retained.VolumeClaims) == 0 || retained.IdentitySecret == "" {
		return fmt.Errorf("collect verified resource roles and identity before purge: %w", storage.ErrConflict)
	}
	unregCtx, cancel := context.WithTimeout(context.Background(), registerTimeout)
	_ = c.runtime.Unregister(unregCtx, id) // 幂等：released 路径已注销，此处兜底
	cancel()
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), provisionTimeout)
	err = c.operator.DeleteWithPVCs(deleteCtx, retained)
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

// finishPurge 真删行收尾（ADR 0013）：删除容器行，成功后
// 记完成审计。失败窗口重入幂等——行已删时 Purge 入口 GetContainer 先行返回
// ErrNotFound（HTTP 404），不会重复走到这里。与 Purge 其余清理写一致用
// Background 派生 ctx：客户端断连不阻断收尾（残留行由重入补完）。
func (c *Creator) finishPurge(id string) error {
	delCtx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.DeleteContainer(delCtx, id); err != nil {
		return err
	}
	c.audit("container.purge.completed", "container:"+id, nil)
	return nil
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

// resolveResidentAgents validates an explicit whole-group selection. Default is
// Codex+OMP; framework is optional and must match the derived primary.
func resolveResidentAgents(requested []string, framework string) ([]string, string, error) {
	if len(requested) == 0 {
		requested = []string{codex.Framework, omp.Framework}
	}
	seen := make(map[string]struct{}, len(requested))
	agents := make([]string, 0, len(requested))
	for _, name := range requested {
		if !workerimage.IsResidentAgent(name) {
			return nil, "", fmt.Errorf("unknown resident agent %q: %w", name, storage.ErrInvalid)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, "", fmt.Errorf("duplicate resident agent %q: %w", name, storage.ErrInvalid)
		}
		seen[name] = struct{}{}
		agents = append(agents, name)
	}
	primary := omp.Framework
	if _, ok := seen[codex.Framework]; ok {
		primary = codex.Framework
	}
	if framework != "" && framework != primary {
		return nil, "", fmt.Errorf("framework %q does not match selected agents: %w", framework, storage.ErrInvalid)
	}
	return agents, primary, nil
}

func containsAgent(agents []string, name string) bool {
	for _, agent := range agents {
		if agent == name {
			return true
		}
	}
	return false
}

func appliedInputOf(snapshot ompconfig.Snapshot) *storage.AppliedOMPInput {
	return &storage.AppliedOMPInput{
		ConfigID:     snapshot.ConfigID,
		Version:      snapshot.Version,
		ConfigYAML:   snapshot.ConfigYAML,
		ModelsYAML:   snapshot.ModelsYAML,
		ConfigSHA256: snapshot.ConfigSHA256,
		ModelsSHA256: snapshot.ModelsSHA256,
	}
}

// cleanupOMPSecret removes only a Secret this call created for an id that never
// gained a container row (never touches an existing instance's Secret).
func (c *Creator) cleanupOMPSecret(ctx context.Context, containerID string, created bool) error {
	if !created || c.omp == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if _, err := c.store.GetContainer(cleanupCtx, containerID); err == nil {
		return nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("check container before OMP Secret cleanup: %w", err)
	}
	if err := c.omp.DeleteInstanceModels(cleanupCtx, containerID); err != nil {
		return fmt.Errorf("clean up unaccepted OMP models Secret: %w", err)
	}
	return nil
}

func defaultResourcesJSON() string {
	return fmt.Sprintf(`{"requests":{"cpu":%q,"memory":%q},"limits":{"cpu":%q,"memory":%q}}`, DefaultCPURequest, DefaultMemoryRequest, DefaultCPULimit, DefaultMemoryLimit)
}

// sha256Hex 内容 hash（hex 小写）。CM data 值与 pod 内挂载文件字节一致
// （renderConfigMap 四键原样透传 + ConfigMap 卷挂载 verbatim 写入），CP 侧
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
	out := storage.K8sRefs{Deployment: refs.Deployment, Service: refs.Service, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims, IdentitySecret: refs.IdentitySecret, Complete: complete, Source: "provisioned"}
	if refs.Secret != "" {
		out.SecretRefs = []string{refs.Secret}
	}
	return out
}

// refsFromStoredOrID uses ID only to locate a legacy Deployment for inspection.
// Data and identity names are never invented for recovery or destruction.
func refsFromStoredOrID(container storage.Container, namespace string) k8s.ObjectRefs {
	refs := k8s.ObjectRefs{Namespace: namespace, ContainerID: container.ID, Deployment: container.ID}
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
	refs.PVCs = append([]string(nil), stored.PVCs...)
	refs.VolumeClaims = stored.VolumeClaims
	refs.IdentitySecret = stored.IdentitySecret
	if len(stored.SecretRefs) > 0 && stored.SecretRefs[0] != "" {
		refs.Secret = stored.SecretRefs[0]
	}
	return refs
}
