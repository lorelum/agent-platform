// Package environment owns resident resource lifecycle and recovery.
package environment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
)

// RuntimeRegistrar 是部署态 runtime 连接管理器的窄接口。M2-d 提供真实实现；
// b2 在此之前使用显式失败的 unavailable 实现，禁止用恒成功 noop 制造虚假 running。
type RuntimeRegistrar interface {
	Register(context.Context, string, ObjectRefs) error
	// Attach 登记连接意图：handle 缺失则启动后台连接，立即返回、不等待健康；
	// created 报告本次是否新建。无远程通道的实现显式返回 ErrRuntimeUnavailable。
	Attach(containerID string, refs ObjectRefs) (created bool, err error)
	Unregister(context.Context, string) error
}

type unavailableRuntimeRegistrar struct{}

func NewUnavailableRuntimeRegistrar() RuntimeRegistrar { return unavailableRuntimeRegistrar{} }
func (unavailableRuntimeRegistrar) Register(context.Context, string, ObjectRefs) error {
	return ErrRuntimeUnavailable
}
func (unavailableRuntimeRegistrar) Attach(string, ObjectRefs) (bool, error) {
	return false, ErrRuntimeUnavailable
}
func (unavailableRuntimeRegistrar) Unregister(context.Context, string) error {
	return ErrRuntimeUnavailable
}

type ReadyWaiter interface {
	WaitReady(context.Context, ObjectRefs) error
}

// Service is the single resident lifecycle owner.
type Service struct {
	store            Store
	operator         WorkerOperator
	waiter           ReadyWaiter
	runtime          RuntimeRegistrar
	k8sNamespace     string
	logger           *slog.Logger
	ops              containerOperationLocks
	projection       ProjectionProvider
	bridgeResolver   BridgeResolver
	bridge           workerBridgeOperator
	postReady        func(context.Context, string)
	runRelease       RunReleaseCoordinator
	failureMu        sync.Mutex
	failureAuditSeen map[string]string
	paseoStateMu     sync.Mutex
	paseoStateChange chan struct{}
	onWorkerReleased func(string)
}

func NewService(store Store, operator WorkerOperator, waiter ReadyWaiter, runtime RuntimeRegistrar, namespace string, logger *slog.Logger) *Service {
	if runtime == nil {
		runtime = NewUnavailableRuntimeRegistrar()
	}
	if logger == nil {
		logger = slog.Default()
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = "agents"
	}
	return &Service{store: store, operator: operator, waiter: waiter, runtime: runtime, k8sNamespace: namespace, logger: logger, ops: newContainerOperationLocks(), failureAuditSeen: make(map[string]string)}
}

func (c *Service) namespace() string {
	if c.k8sNamespace != "" {
		return c.k8sNamespace
	}
	return "agents"
}

func (c *Service) provision(container Container) {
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

func (c *Service) provisionLocked(container Container) {
	c.provisionLockedWithContext(context.Background(), container)
}

func (c *Service) provisionLockedWithContext(parent context.Context, container Container) {
	ctx, cancel := context.WithTimeout(parent, provisionTimeout)
	defer cancel()
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		c.fail(container.ID, "spec", err)
		return
	}
	var refs ObjectRefs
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
	err = c.waitWorkerReady(readyCtx, spec, refs)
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
	c.syncWorkerBridge(parent, spec, refs)
	c.clearFailureAudit(container.ID)
	c.audit("container.create.running", "container:"+container.ID, map[string]any{"status": "running"})
	c.ready(parent, container.ID)
}

// RetryRegister 注册恢复轻路径（#88）：refs 完整时只重试注册，不重跑
// Provision/WaitReady；先核验/恢复保留资源，不创建数据卷。容器锁由调用方持有。
// 活体证明：runtime 在 pod 内应答
// 即蕴含 Service 存在、Pod 调度与进程健康——注册成功即足证，无需额外探测。
func (c *Service) RetryRegister(ctx context.Context, container Container) {
	if container.Status != "failed" || container.FailureReason != FailureReasonRuntimeUnavailable {
		return
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		c.fail(container.ID, "spec", err)
		return
	}
	if spec.ExistingRefs == nil {
		c.fail(container.ID, "refs", fmt.Errorf("%w: retry requires retained references", ErrSpecDrift))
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
	refs := refsFromStoredOrID(container, c.namespace())
	if spec.Bridge != nil {
		readyCtx, readyCancel := context.WithTimeout(ctx, readyTimeout)
		err := c.waitWorkerReady(readyCtx, spec, refs)
		readyCancel()
		if err != nil {
			c.logger.Warn("bridge Worker is not ready for recovery", "container", container.ID, "err", err)
			return
		}
	}
	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	err = c.runtime.Register(regCtx, container.ID, refs)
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
	c.syncWorkerBridge(ctx, spec, refs)
	c.clearFailureAudit(container.ID)
	c.audit("container.register.recovered", "container:"+container.ID, map[string]any{"status": "running", "path": "light"})
	c.ready(ctx, container.ID)
}

// workerSpec 是 provision 与 reconcile 的共同期望态入口（#111）：绑定
// catalog profile 的容器在此渲染出 profile 驱动的 model-catalog.json，
// 两条链天然对同一期望态收敛。profile 读取/渲染失败显式返回错误（fail-closed，
// 不静默回落 baseline catalog——否则集群侧与 DB 期望态各执一词）。
func (c *Service) workerSpec(ctx context.Context, container Container) (WorkerSpec, error) {
	savedTarget, err := ParseK8sRefs(container.K8sRefsJSON)
	if err != nil || savedTarget.Combination == nil {
		return WorkerSpec{}, fmt.Errorf("%w: one-piece worker recovery is no longer supported; original resources are retained", apperr.ErrConflict)
	}
	if err := savedTarget.Combination.Validate(); err != nil {
		return WorkerSpec{}, err
	}
	if err := ValidateStorageLayoutVersion(savedTarget.StorageLayoutVersion); err != nil {
		return WorkerSpec{}, err
	}
	bridge, err := c.resolveBridge(container.ID, *savedTarget.Combination, savedTarget.StorageLayoutVersion)
	if err != nil {
		return WorkerSpec{}, err
	}
	if savedTarget.Combination.LarkVersion != "" && savedTarget.LarkDeliveryVersion != "1" {
		return WorkerSpec{}, fmt.Errorf("old Lark layout requires explicit maintenance before reconciliation: %w", apperr.ErrConflict)
	}
	image := savedTarget.Combination.Base
	agentImages := make(map[string]ImageSpec, len(savedTarget.Combination.Agents))
	for agent, ref := range savedTarget.Combination.Agents {
		agentImages[agent] = ImageSpec{Repository: ref.Repository, Tag: ref.Tag}
	}
	var resources ResourceSpec
	if container.ResourcesJSON != "" {
		resources, err = ParseResourceSpec([]byte(container.ResourcesJSON))
		if err != nil {
			return WorkerSpec{}, fmt.Errorf("container %s resources: %w", container.ID, err)
		}
	}
	projection, ompProjection, githubSecret, err := c.prepareProjection(ctx, container, savedTarget.Combination.Agents)
	if err != nil {
		return WorkerSpec{}, err
	}
	namespace := c.namespace()
	// strict stored-refs interpretation for supply/reconcile/retry: Complete is
	// required before refs become a resume spec, malformed JSON fails closed.
	// Deployment/Service/ConfigMap/PVC names come only from stored fields rather
	// than defaults; the IPC Secret name is derived from the container ID. The
	// best-effort refsFromStoredOrID path below intentionally has different
	// semantics.
	var existingRefs *ObjectRefs
	if savedTarget.Complete {
		refs := ObjectRefs{Namespace: namespace, ContainerID: container.ID, Deployment: savedTarget.Deployment, Service: savedTarget.Service, ConfigMap: savedTarget.ConfigMap, VolumeClaims: savedTarget.VolumeClaims, IdentitySecret: savedTarget.IdentitySecret, Secret: IPCSecretName(container.ID), StorageLayoutVersion: savedTarget.StorageLayoutVersion}
		if len(savedTarget.SecretRefs) > 0 {
			refs.Secret = savedTarget.SecretRefs[0]
		}
		existingRefs = &refs
	}
	return WorkerSpec{
		ExistingRefs: existingRefs,
		ContainerID:  container.ID, Name: container.Name, Framework: container.Framework, Namespace: namespace,
		Image:                       ImageSpec{Repository: image.Repository, Tag: image.Tag},
		AgentImages:                 agentImages,
		Bridge:                      bridge,
		CustomEnabled:               container.CustomEnabled,
		WorkerContent:               savedTarget.VolumeClaims["worker-content"] != "",
		WorkerContentPending:        savedTarget.WorkerContentPending,
		StorageLayoutVersion:        savedTarget.StorageLayoutVersion,
		GHVersion:                   savedTarget.Combination.GHVersion,
		MCPVersion:                  savedTarget.Combination.MCPVersion,
		LarkVersion:                 savedTarget.Combination.LarkVersion,
		PluginInstallVersion:        savedTarget.Combination.PluginInstallVersion,
		WorkerTerminalVersion:       savedTarget.Combination.WorkerTerminalVersion,
		WorkerSkillsVersion:         savedTarget.Combination.WorkerSkillsVersion,
		OMPCustomImageVolumeVersion: savedTarget.Combination.OMPCustomImageVolumeVersion,
		GitHubSecret:                githubSecret,
		Resources: ResourceSpec{
			Requests: ResourceValues{CPU: resources.Requests.CPU, Memory: resources.Requests.Memory},
			Limits:   ResourceValues{CPU: resources.Limits.CPU, Memory: resources.Limits.Memory},
		},
		Config: projection,
		OMP:    ompProjection,
		SecretRefs: []SecretRef{
			{EnvVar: "PASEO_PASSWORD", SecretName: container.ID + "-paseo-password", Key: "password"},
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
func (c *Service) setStatusGuarded(ctx context.Context, id, from, to string) error {
	if !transitionAllowed(from, to) {
		return fmt.Errorf("%w: 非法状态迁移 %s → %s（白名单拒绝，未写入）", apperr.ErrConflict, from, to)
	}
	if err := c.store.SetContainerStatus(ctx, id, to); err != nil {
		return err
	}
	if from != to {
		c.notifyPaseoStateChange()
	}
	return nil
}

// Release 释放（#117 重定义：停算力保对象）：Unregister → ConditionalRelease
// CAS（先）→ Scale 0（后）。顺序硬约束——CAS 前的 60s reconcile 窗口会按旧
// 状态期望（replicas=1）把 0 副本修回（仓库第五起 drift 预防位）。CAS 成功
// 后链中断由 reconcile 按 released⇒0 自愈。幂等：已 released 直接成功。
func (c *Service) Release(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status == "released" {
		if _, _, err := c.drainRunRelease(context.WithoutCancel(ctx), container); err != nil {
			c.logger.Warn("continue Worker drain", "container", id, "err", err)
		}
		return c.store.SetContainerStatus(ctx, id, "released")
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
	originalPod := c.releasePod(context.WithoutCancel(ctx), container)
	// CAS（先）：creating 等不可释状态在此被拒，DB 期望态先切换
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), writeTimeout)
	ok, err := c.store.ConditionalRelease(releaseCtx, id, originalPod)
	releaseCancel()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %w: 容器状态 %q 不可释放（仅 running/failed）", apperr.ErrConflict, ErrInvalidState, container.Status)
	}
	c.notifyPaseoStateChange()
	c.notifyWorkerReleased(id)
	c.AuditFor(ctx, "container.transition", "container:"+id, map[string]any{"from": container.Status, "to": "released"})
	_, err = c.stopReleased(context.WithoutCancel(ctx), container)
	if err != nil {
		// 期望态已 released，失败不回滚——reconcile 下一轮按 released⇒0 收敛
		c.logger.Error("release scale 0 失败（reconcile 将收敛）", "container", id, "err", err)
	}
	c.clearFailureAudit(id)
	c.AuditFor(ctx, "container.release", "container:"+id, map[string]any{"status": "released", "replicas": 0})
	return nil
}

// Restart 重启 running 容器：annotation 触发 Deployment 滚动重建（PVC 与
// 对象全保留），状态保持 running——**非状态迁移**，不经 transitionWhitelist、
// 不写 DB 期望态。收敛场景：激活链断在 ConfigMap patch 后、Restart 前时，
// 期望配置已写入但 pod 仍是旧的，人工 restart 让其生效。非 running 拒绝
// （ErrConflict → 409 INVALID_STATE）：released 的恢复入口是独立 wake
// 操作（语义不合并），creating/deleting 各有自己的收敛路径。
func (c *Service) Restart(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status != "running" {
		return fmt.Errorf("%w: %w: 容器状态 %q，仅 running 可重启", apperr.ErrConflict, ErrInvalidState, container.Status)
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
	c.AuditFor(ctx, "container.restart", "container:"+id, map[string]any{"status": "running", "mode": "rolling-rebuild"})
	return nil
}

// Purge 真删除（#117 deleting 路径；ADR 0013 起真删行）：released →
// deleting → 按固定角色删全部对象、数据 PVC 与 owned Secret（两阶段归属校验）→ 删除
// containers 行（名字/幂等键随之释放；audit_logs 无
// FK，历史审计完整）。deleting 为瞬态——仅执行中/失败残留可见，重入幂等
// 补完 DB 收尾（对象在首次执行已删净）。
func (c *Service) Purge(ctx context.Context, id string) error {
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.Status == "deleting" {
		// 幂等重入（ADR 0013）：deleting 仅在 DeleteWithPVCs 成功后写入，
		// 对象已删净，补完 DB 收尾即完成
		return c.finishPurge(ctx, id)
	}
	if container.Status == StatusReleased {
		if _, _, err := c.drainRunRelease(ctx, container); err != nil {
			return fmt.Errorf("Worker release has not settled: %w", err)
		}
	}
	if container.Status != "released" {
		return fmt.Errorf("%w: %w: 容器状态 %q，需先 release（真删除仅接受 released）", apperr.ErrConflict, ErrInvalidState, container.Status)
	}
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	retained := refsFromStoredOrID(container, c.namespace())
	if len(retained.VolumeClaims) == 0 || retained.IdentitySecret == "" {
		return fmt.Errorf("collect verified resource roles and identity before purge: %w", apperr.ErrConflict)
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
	c.AuditFor(ctx, "container.transition", "container:"+id, map[string]any{"from": "released", "to": "deleting"})
	return c.finishPurge(ctx, id)
}

// finishPurge 真删行收尾（ADR 0013）：删除容器行，成功后
// 记完成审计。失败窗口重入幂等——行已删时 Purge 入口 GetContainer 先行返回
// ErrNotFound（HTTP 404），不会重复走到这里。与 Purge 其余清理写一致用
// 脱离请求取消但保留操作者：客户端断连不阻断收尾。
func (c *Service) finishPurge(ctx context.Context, id string) error {
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if err := c.store.DeleteContainer(delCtx, id); err != nil {
		return err
	}
	c.notifyPaseoStateChange()
	c.AuditFor(ctx, "container.purge.completed", "container:"+id, nil)
	return nil
}

func (c *Service) writeRefsWithContext(parent context.Context, id string, refs K8sRefs) error {
	ctx, cancel := context.WithTimeout(parent, writeTimeout)
	defer cancel()
	return c.store.SetK8sRefs(ctx, id, refs)
}

func (c *Service) fail(id, stage string, cause error) {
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

func (c *Service) clearFailureAudit(id string) {
	c.failureMu.Lock()
	delete(c.failureAuditSeen, id)
	c.failureMu.Unlock()
}

func failureReasonFor(stage string, cause error) string {
	switch {
	case errors.Is(cause, ErrImagePullBackoff):
		return FailureReasonImagePullBackoff
	case errors.Is(cause, ErrQuotaExceeded):
		return FailureReasonQuotaExceeded
	case errors.Is(cause, ErrPVCConflict):
		return FailureReasonPVCConflict
	case errors.Is(cause, ErrSpecDrift):
		return FailureReasonSpecDrift
	case errors.Is(cause, ErrObjectNotFound):
		return FailureReasonObjectMissing
	case errors.Is(cause, ErrRuntimeUnavailable):
		return FailureReasonRuntimeUnavailable
	case stage == "ready" && errors.Is(cause, context.DeadlineExceeded):
		return FailureReasonReadyTimeout
	default:
		return FailureReasonProvisionFailed
	}
}

func (c *Service) AuditFor(ctx context.Context, action, target string, detail any) {
	c.auditWithActor(accounts.ActorID(ctx), action, target, detail)
}

func (c *Service) audit(action, target string, detail any) {
	c.auditWithActor("system", action, target, detail)
}

func (c *Service) auditWithActor(actor, action, target string, detail any) {
	raw, err := json.Marshal(detail)
	if err != nil {
		c.logger.Error("marshal lifecycle audit", "action", action, "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.AppendAuditLog(ctx, &audit.AuditLog{ID: "audit-" + newAuditID(), Who: actor, Action: action, Target: target, DetailJSON: string(raw)}); err != nil {
		c.logger.Error("write lifecycle audit", "action", action, "err", err)
	}
}

// resolveResidentAgents validates an explicit whole-group selection. Default is
// Codex+OMP; framework is optional and must match the derived primary.
func resolveResidentAgents(requested []string, framework string) ([]string, string, error) {
	return resolveResidentAgentsWith(residentagents.Default(), requested, framework)
}

func resolveResidentAgentsWith(manifest residentagents.Manifest, requested []string, framework string) ([]string, string, error) {
	if len(requested) == 0 {
		requested = []string{"codex", "omp"}
	}
	seen := make(map[string]struct{}, len(requested))
	agents := make([]string, 0, len(requested))
	for _, name := range requested {
		if !manifest.Contains(name) {
			return nil, "", fmt.Errorf("unknown resident agent %q: %w", name, apperr.ErrInvalid)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, "", fmt.Errorf("duplicate resident agent %q: %w", name, apperr.ErrInvalid)
		}
		seen[name] = struct{}{}
		agents = append(agents, name)
	}
	primary, ok := manifest.Primary(seen)
	if !ok {
		return nil, "", fmt.Errorf("resident agent selection is empty: %w", apperr.ErrInvalid)
	}
	if framework != "" && framework != primary {
		return nil, "", fmt.Errorf("framework %q does not match selected agents: %w", framework, apperr.ErrInvalid)
	}
	return agents, primary, nil
}

// PaseoHostnamePrefix identifies managed Worker hosts during Central admission.
const PaseoHostnamePrefix = "ctr-"

var auditSequence atomic.Uint64

func newAuditID() string { return fmt.Sprintf("%d-%d", time.Now().UnixNano(), auditSequence.Add(1)) }

func storageRefsFromK8s(refs ObjectRefs, complete bool) K8sRefs {
	out := K8sRefs{Deployment: refs.Deployment, Service: refs.Service, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims, IdentitySecret: refs.IdentitySecret, Complete: complete, Source: "provisioned", StorageLayoutVersion: refs.StorageLayoutVersion}
	if refs.Secret != "" {
		out.SecretRefs = []string{refs.Secret}
	}
	return out
}

// refsFromStoredOrID uses ID only to locate a legacy Deployment for inspection.
// Data and identity names are never invented for recovery or destruction.
func refsFromStoredOrID(container Container, namespace string) ObjectRefs {
	if container.K8sRefsJSON != "" {
		if stored, err := ParseK8sRefs(container.K8sRefsJSON); err == nil {
			return objectRefsFromStored(container.ID, namespace, &stored)
		}
	}
	return ObjectRefs{Namespace: namespace, ContainerID: container.ID, Deployment: container.ID}
}

func objectRefsFromStored(id, namespace string, stored *K8sRefs) ObjectRefs {
	refs := ObjectRefs{Namespace: namespace, ContainerID: id, Deployment: id}
	if stored.Deployment != "" {
		refs.Deployment = stored.Deployment
	}
	if stored.Service != "" {
		refs.Service = stored.Service
	}
	if stored.ConfigMap != "" {
		refs.ConfigMap = stored.ConfigMap
	}
	refs.PVCs = stored.PVCs
	refs.VolumeClaims = stored.VolumeClaims
	refs.IdentitySecret = stored.IdentitySecret
	refs.StorageLayoutVersion = stored.StorageLayoutVersion
	if len(stored.SecretRefs) > 0 && stored.SecretRefs[0] != "" {
		refs.Secret = stored.SecretRefs[0]
	}
	return refs
}
