// Package lifecycle 负责容器供给的最小编排。
//
// 创建链路由本包统一串联 storage、k8s WorkerOperator 与 runtime 注册器；
// client-go 类型只停留在 internal/k8s。完整 reconcile、idle 回收和 runtime
// 部署化由后续任务负责。
package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

	provisionTimeout = 120 * time.Second
	readyTimeout     = 300 * time.Second
	registerTimeout  = 60 * time.Second
	writeTimeout     = 10 * time.Second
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
	cfg      *config.Config
	logger   *slog.Logger
	ops      containerOperationLocks

	failureMu        sync.Mutex
	failureAuditSeen map[string]string
}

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

// Sweep 在控制面启动后收敛上一次进程遗留的 creating 记录；不碰 Kubernetes 对象。
func (c *Creator) Sweep(ctx context.Context) error {
	count, err := c.store.MarkCreatingFailed(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		c.audit("container.create.failed", "containers", map[string]any{
			"stage": "sweep", "affected": count, "reason": "process restart",
		})
	}
	return nil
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
	refs, err := c.operator.Provision(ctx, c.workerSpec(container))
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
	err = c.store.SetContainerStatus(statusCtx, container.ID, "running")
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

// RetryRegister 注册恢复轻路径（#88）：refs 完整时只重试注册，不重跑
// Provision/WaitReady。容器锁由调用方持有。活体证明：runtime 在 pod 内应答
// 即蕴含 Service 存在、Pod 调度与进程健康——不额外调 Observe。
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

func (c *Creator) workerSpec(container storage.Container) k8s.WorkerSpec {
	resources, err := storage.ParseResourceSpec([]byte(container.ResourcesJSON))
	if err != nil {
		c.logger.Error("decode stored worker resources", "container", container.ID, "err", err)
		resources = storage.ResourceSpec{}
	}
	projection := k8s.DefaultConfigProjection()
	projection.DesiredConfigJSON = container.ConfigJSON
	secretName := "happy-secrets"
	repository, digest := "ghcr.io/lorelum/agent-platform/codex-worker", ""
	namespace := "agents"
	if c.cfg != nil {
		secretName = c.cfg.WorkerSecretName
		repository, digest = c.cfg.WorkerImageRepository, c.cfg.WorkerImageDigest
		namespace = c.cfg.K8sNamespace
	}
	return k8s.WorkerSpec{
		ContainerID: container.ID, Name: container.Name, Framework: container.Framework, Namespace: namespace,
		Image: k8s.ImageSpec{Repository: repository, Digest: digest},
		Resources: k8s.ResourceSpec{
			Requests: k8s.ResourceValues{CPU: resources.Requests.CPU, Memory: resources.Requests.Memory},
			Limits:   k8s.ResourceValues{CPU: resources.Limits.CPU, Memory: resources.Limits.Memory},
		},
		Config: projection,
		SecretRefs: []k8s.SecretRef{
			{EnvVar: "CODEX_WS_TOKEN", SecretName: secretName, Key: "codex-ws-token"},
			{EnvVar: "PASEO_PASSWORD", SecretName: secretName, Key: "paseo-password"},
		},
	}
}

// Release 是创建链路的最小人工清理闭环。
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
	refs := refsFromStoredOrID(container, c.namespace())
	unregCtx, cancel := context.WithTimeout(context.Background(), registerTimeout)
	err = c.runtime.Unregister(unregCtx, id)
	cancel()
	if err != nil {
		return err
	}
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), provisionTimeout)
	err = c.operator.Delete(deleteCtx, refs)
	deleteCancel()
	if err != nil {
		return err
	}
	statusCtx, statusCancel := context.WithTimeout(context.Background(), writeTimeout)
	err = c.store.SetContainerStatus(statusCtx, id, "released")
	statusCancel()
	if err != nil {
		return err
	}
	c.clearFailureAudit(id)
	c.audit("container.release", "container:"+id, map[string]any{"status": "released"})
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
