package environment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/workerimage"
)

const (
	DefaultReconcileInterval    = 60 * time.Second
	defaultReconcileConcurrency = 4
	reconcileListTimeout        = 10 * time.Second
	reconcileOperationTimeout   = 30 * time.Second
	retryMinimumAge             = 60 * time.Second
)

// Reconciler 周期性把 SQLite 期望态与 Kubernetes 实态重新对齐。
// 它只做补偿性检查，不使用 informer，也不自动删除孤儿资源。
type Reconciler struct {
	creator     *Service
	logger      *slog.Logger
	interval    time.Duration
	concurrency int

	cycleMu sync.Mutex
	running bool

	orphanMu      sync.Mutex
	auditedOrphan map[string]struct{}
	retryMu       sync.Mutex
	auditedRetry  map[string]map[string]struct{}
}

func NewReconciler(creator *Service, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		creator:       creator,
		logger:        logger,
		interval:      DefaultReconcileInterval,
		concurrency:   defaultReconcileConcurrency,
		auditedOrphan: make(map[string]struct{}),
		auditedRetry:  make(map[string]map[string]struct{}),
	}
}

// Run 立即执行一次，然后按 interval 周期执行；单轮错误只记录，不终止服务。
func (r *Reconciler) Run(ctx context.Context) error {
	if r == nil || r.creator == nil {
		return errors.New("lifecycle: nil reconciler")
	}
	inbox, err := r.creator.openWakeInbox(ctx)
	if err != nil {
		return err
	}
	var wakes sync.WaitGroup
	defer r.creator.closeWakeInbox()
	defer wakes.Wait()
	interval := r.interval
	if interval <= 0 {
		interval = DefaultReconcileInterval
	}
	r.runCycle(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.runCycle(ctx)
		case <-inbox.ready:
			for id := range inbox.take() {
				if ctx.Err() != nil {
					break
				}
				wakes.Go(func() { r.reconcileContainer(ctx, id, true) })
			}
		}
	}
	return nil
}

func (r *Reconciler) runCycle(ctx context.Context) {
	if !r.beginCycle() {
		r.logger.Debug("skip overlapping reconcile cycle")
		return
	}
	defer r.endCycle()
	if err := r.ReconcileOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		r.logger.Error("reconcile cycle failed", "err", err)
	}
}

func (r *Reconciler) beginCycle() bool {
	r.cycleMu.Lock()
	defer r.cycleMu.Unlock()
	if r.running {
		return false
	}
	r.running = true
	return true
}

func (r *Reconciler) endCycle() {
	r.cycleMu.Lock()
	r.running = false
	r.cycleMu.Unlock()
}

// ReconcileOnce 执行一轮 DB 容器对拍和 Kubernetes 孤儿扫描。
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.creator == nil || r.creator.store == nil {
		return errors.New("lifecycle: invalid reconciler")
	}
	if r.creator.operator == nil {
		return ErrOperatorUnavailable
	}
	listCtx, cancel := context.WithTimeout(ctx, reconcileListTimeout)
	containers, err := r.creator.store.ListContainers(listCtx)
	cancel()
	if err != nil {
		return err
	}
	ids := make(map[string]struct{}, len(containers))
	var periodic, lifecycle []string
	for _, snapshot := range containers {
		ids[snapshot.ID] = struct{}{}
		switch snapshot.Status {
		case StatusRunning, StatusReleased:
			periodic = append(periodic, snapshot.ID)
		case "deleting":
			continue
		default:
			lifecycle = append(lifecycle, snapshot.ID)
		}
	}
	limit := r.concurrency
	if limit <= 0 {
		limit = defaultReconcileConcurrency
	}
	periodicCh := make(chan string, len(containers))
	for _, id := range periodic {
		periodicCh <- id
	}
	var wg sync.WaitGroup
	var lifecycleChecked sync.WaitGroup
	// Run long-lived creating/failed recovery outside the bounded periodic
	// worker pool so blocked WaitReady/Provision calls cannot starve running
	// Worker reconciliation and bridge target recovery. Authoritative status
	// is rechecked under tryLock so post-list transitions (e.g. Wake
	// released->creating or creating->running) are routed to the right pool.
	for _, id := range lifecycle {
		if ctx.Err() != nil {
			break
		}
		lifecycleChecked.Add(1)
		wg.Go(func() {
			r.reconcileLifecycleCandidate(ctx, id, periodicCh, &lifecycleChecked)
		})
	}
	wg.Go(func() {
		lifecycleChecked.Wait()
		close(periodicCh)
	})
	workers := min(limit, len(periodic)+len(lifecycle))
	for range workers {
		wg.Go(func() {
			for id := range periodicCh {
				if ctx.Err() != nil {
					return
				}
				r.reconcilePeriodicCandidate(ctx, id, &wg)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return r.reconcileOrphans(ctx, ids)
}

func (r *Reconciler) reconcileLifecycleCandidate(ctx context.Context, id string, periodicCh chan<- string, checked *sync.WaitGroup) {
	checkedDone := false
	markChecked := func() {
		if !checkedDone {
			checkedDone = true
			checked.Done()
		}
	}
	defer markChecked()
	unlock, ok := r.creator.ops.tryLock(id)
	if !ok {
		r.logger.Debug("defer busy container reconcile", "container", id)
		return
	}
	current, err := r.creator.store.GetContainer(ctx, id)
	if err != nil {
		unlock()
		r.logger.Error("reconcile container lookup failed", "container", id, "err", err)
		return
	}
	switch current.Status {
	case StatusRunning, StatusReleased:
		// Transitioned to a periodic status since ListContainers; route into
		// the bounded periodic pool before closing periodicCh.
		unlock()
		periodicCh <- id
		return
	default:
		markChecked()
		defer unlock()
		r.reconcileLocked(ctx, current)
	}
}

func (r *Reconciler) reconcilePeriodicCandidate(ctx context.Context, id string, wg *sync.WaitGroup) {
	unlock, ok := r.creator.ops.tryLock(id)
	if !ok {
		r.logger.Debug("defer busy container reconcile", "container", id)
		return
	}
	current, err := r.creator.store.GetContainer(ctx, id)
	if err != nil {
		unlock()
		r.logger.Error("reconcile container lookup failed", "container", id, "err", err)
		return
	}
	switch current.Status {
	case "creating", "failed":
		// Transitioned to a long-lived lifecycle state (e.g. Wake
		// released->creating) since ListContainers; hand off outside the
		// bounded pool immediately so Provision/WaitReady cannot occupy a slot.
		wg.Go(func() {
			defer unlock()
			r.reconcileLocked(ctx, current)
		})
		return
	default:
		defer unlock()
		r.reconcileLocked(ctx, current)
	}
}

func (r *Reconciler) reconcileContainer(ctx context.Context, id string, wakeOnly bool) {
	// A busy container is either already being reconciled or will be retried
	// by periodic compensation. Never queue behind a user operation.
	unlock, ok := r.creator.ops.tryLock(id)
	if !ok {
		r.logger.Debug("defer busy container reconcile", "container", id)
		return
	}
	defer unlock()
	current, err := r.creator.store.GetContainer(ctx, id)
	if err != nil {
		r.logger.Error("reconcile container lookup failed", "container", id, "err", err)
		return
	}
	if wakeOnly && current.Status != "creating" {
		return
	}
	r.reconcileLocked(ctx, current)
}

func (r *Reconciler) reconcileLocked(ctx context.Context, current Container) {
	switch current.Status {
	case "creating":
		r.creator.provisionLockedWithContext(ctx, current)
	case "failed":
		r.retryFailed(ctx, current)
	case "running":
		r.clearRetryAudit(current.ID)
		r.reconcileRunning(ctx, current)
	case "released":
		r.reconcileReleased(ctx, current)
	case "deleting":
		return
	default:
		r.logger.Warn("reconcile skipped unknown container status", "container", current.ID, "status", current.Status)
	}
}

// attachRunning registers missing channels under the container lock without
// waiting for health or invoking retained-resource recovery.
func (r *Reconciler) attachRunning(current Container) {
	created, err := r.creator.runtime.Attach(current.ID, refsFromStoredOrID(current, r.creator.namespace()))
	if err != nil {
		r.logger.Warn("runtime 通道登记失败（下轮对拍重试）", "container", current.ID, "err", err)
		return
	}
	if created {
		r.logger.Info("runtime 通道登记已启动", "container", current.ID)
	}
}

func (r *Reconciler) retryFailed(ctx context.Context, current Container) {
	if !retryableFailureReason(current.FailureReason) || !retryEligible(current.UpdatedAt, time.Now().UTC()) {
		return
	}
	// 轻路径（#88）：refs 完整只重注册；不完整（partial refs）回落重路径
	if current.FailureReason == FailureReasonRuntimeUnavailable && refsComplete(current.K8sRefsJSON) {
		r.creator.RetryRegister(ctx, current)
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, reconcileListTimeout)
	retried, err := r.creator.store.RetryFailedContainer(writeCtx, current.ID)
	cancel()
	if err != nil {
		r.logger.Error("retry failed container state failed", "container", current.ID, "reason", current.FailureReason, "err", err)
		return
	}
	if !retried {
		return
	}
	r.auditRetry(current.ID, current.FailureReason)
	latest, err := r.creator.store.GetContainer(ctx, current.ID)
	if err != nil {
		r.logger.Error("reload retried container failed", "container", current.ID, "err", err)
		return
	}
	r.creator.provisionLockedWithContext(ctx, latest)
}

// retryableFailureReason 与 storage.RetryFailedContainer 的 CAS 白名单同源
// （RetryableFailureReasons）——两处独立维护曾因脱节导致 ready_timeout
// 容器永久 failed（live 事故 2026-09-16，#120 修复不完整）。
func retryableFailureReason(reason string) bool {
	return slices.Contains(RetryableFailureReasons, reason)
}

func retryEligible(updatedAt string, now time.Time) bool {
	if updatedAt == "" {
		return true
	}
	updated, err := time.ParseInLocation("2006-01-02 15:04:05", updatedAt, time.UTC)
	if err != nil {
		return true
	}
	return now.Sub(updated) >= retryMinimumAge
}

func isDefinitiveDesiredSpecError(err error) bool {
	return errors.Is(err, apperr.ErrConflict) ||
		errors.Is(err, apperr.ErrInvalid) ||
		errors.Is(err, apperr.ErrNotFound) ||
		errors.Is(err, workerimage.ErrInvalid) ||
		errors.Is(err, ErrInvalidSpec) ||
		errors.Is(err, ErrSpecDrift) ||
		errors.Is(err, ErrConflict)
}

func (r *Reconciler) reconcileRunning(ctx context.Context, current Container) {
	// 不可渲染的固定期望态（如缺失已受理 catalog）不落 k8s，也不打 failed，
	// 避免误触发 provision。记录后跳过，等待显式数据修复或迁移；
	// 不回读可变 profile，也不回退默认配置。
	spec, err := r.creator.workerSpec(ctx, current)
	if err != nil {
		if isDefinitiveDesiredSpecError(err) {
			r.creator.clearBridgeOnError(ctx, current)
		}
		r.logger.Error("render worker spec from desired state failed", "container", current.ID, "err", err)
		return
	}
	r.attachRunning(current)
	opCtx, cancel := context.WithTimeout(ctx, reconcileOperationTimeout)
	result, err := r.creator.operator.Reconcile(opCtx, spec)
	cancel()
	if err != nil {
		switch {
		case errors.Is(err, ErrObjectNotFound):
			r.creator.clearBridgeOnError(ctx, current)
			r.creator.fail(current.ID, "reconcile", err)
		case errors.Is(err, ErrSpecDrift), errors.Is(err, ErrConflict):
			r.creator.clearBridgeOnError(ctx, current)
			r.creator.fail(current.ID, "reconcile", fmt.Errorf("%w: %v", ErrSpecDrift, err))
		case errors.Is(err, ErrInvalidSpec):
			r.creator.clearBridgeOnError(ctx, current)
			r.logger.Error("reconcile running container invalid spec", "container", current.ID, "err", err)
		default:
			r.logger.Error("reconcile running container failed", "container", current.ID, "err", err)
		}
		return
	}
	if err := r.creator.store.SettleWorkerContent(ctx, current.ID); err != nil {
		r.logger.Error("settle content role", "container", current.ID, "err", err)
		return
	}
	r.creator.syncWorkerBridge(ctx, spec, result.Refs)
	r.creator.ready(ctx, current.ID)
	if result.Changed {
		r.creator.audit("container.reconcile.repaired", "container:"+current.ID, map[string]any{"result": "repaired"})
	}
}

// reconcileReleased released⇒0 收敛（#117）：Release 的 Scale 0 失败（或被人为
// 扩回）由副本对拍修复。对象缺失/不可变漂移只跳过不打 failed——released→
// failed 不在迁移白名单，且对象删除的正规路径是 purge。
func (r *Reconciler) reconcileReleased(ctx context.Context, current Container) {
	if _, _, err := r.creator.drainRunRelease(ctx, current); err != nil {
		r.logger.Warn("released Worker drain pending", "container", current.ID, "err", err)
		return
	}
	spec, err := r.creator.workerSpec(ctx, current)
	if err != nil {
		r.logger.Error("render worker spec from desired state failed", "container", current.ID, "err", err)
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, reconcileOperationTimeout)
	result, err := r.creator.operator.Reconcile(opCtx, spec)
	cancel()
	if err != nil {
		switch {
		case errors.Is(err, ErrObjectNotFound), errors.Is(err, ErrSpecDrift), errors.Is(err, ErrConflict):
			r.logger.Warn("released container drift skipped (purge is the sanctioned removal path)", "container", current.ID, "err", err)
		default:
			r.logger.Error("reconcile released container failed", "container", current.ID, "err", err)
		}
		return
	}
	if err := r.creator.store.SettleWorkerContent(ctx, current.ID); err != nil {
		r.logger.Error("settle content role", "container", current.ID, "err", err)
		return
	}
	if result.Changed {
		r.creator.audit("container.reconcile.repaired", "container:"+current.ID, map[string]any{"result": "repaired", "expectation": "replicas=0"})
	}
}

func (r *Reconciler) reconcileOrphans(ctx context.Context, ids map[string]struct{}) error {
	opCtx, cancel := context.WithTimeout(ctx, reconcileOperationTimeout)
	refs, err := r.creator.operator.ListManaged(opCtx)
	cancel()
	if err != nil {
		return err
	}
	for _, ref := range refs {
		containerID := ref.ContainerID
		if containerID == "" {
			containerID = ref.Deployment
		}
		if _, exists := ids[containerID]; exists {
			continue
		}
		markCtx, cancel := context.WithTimeout(ctx, reconcileOperationTimeout)
		changed, err := r.creator.operator.MarkOrphan(markCtx, ref)
		cancel()
		if err != nil {
			r.logger.Error("mark orphan failed", "container", containerID, "err", err)
			continue
		}
		if changed && r.markedOrphan(containerID) {
			r.creator.audit("container.orphan.marked", "container:"+containerID, map[string]any{"orphan": true})
		}
	}
	return nil
}

func (r *Reconciler) markedOrphan(id string) bool {
	r.orphanMu.Lock()
	defer r.orphanMu.Unlock()
	if _, exists := r.auditedOrphan[id]; exists {
		return false
	}
	r.auditedOrphan[id] = struct{}{}
	return true
}

func (r *Reconciler) clearRetryAudit(id string) {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	delete(r.auditedRetry, id)
}

func (r *Reconciler) auditRetry(id, reason string) {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	reasons := r.auditedRetry[id]
	if reasons == nil {
		reasons = make(map[string]struct{})
		r.auditedRetry[id] = reasons
	}
	if _, exists := reasons[reason]; exists {
		return
	}
	reasons[reason] = struct{}{}
	r.creator.audit("container.reconcile.retry", "container:"+id, map[string]any{"reason": reason})
}

// refsComplete only reads the Complete policy bit used by the wake and retry
// light paths. It trusts the storage writer's "Complete implies fully populated"
// invariant and does not inspect or validate fields; k8s.validateExistingRefs is
// the field-level authority before retained objects are used.
func refsComplete(refsJSON string) bool {
	if refsJSON == "" {
		return false
	}
	var refs K8sRefs
	return json.Unmarshal([]byte(refsJSON), &refs) == nil && refs.Complete
}
