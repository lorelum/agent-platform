package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
)

// DefaultIdleEvalInterval 空闲评估节拍；窗口判定按「首次全闲时刻 + idleForMinutes」，
// 节拍只决定观察密度，不参与窗口语义。
const DefaultIdleEvalInterval = 60 * time.Second

const (
	idleListTimeout     = 10 * time.Second
	idlePolicyTimeout   = 5 * time.Second
	idleActivityTimeout = 10 * time.Second
	idleReleaseTimeout  = 30 * time.Second
)

// IdleEvaluator 周期评估 running 容器是否连续全闲达到策略窗口，达到则触发
// Release（Scale 0，#117）。语义边界：
//   - idle_policy 列 NULL/空 = 自动释放关闭（GetIdlePolicyConfigured）；
//     GetIdlePolicy 的默认 30min 仅是展示建议值，评估器不当启用。
//   - Exempt=true 跳过（豁免容器永不被自动回收）。
//   - 阻塞（Turns unknown / ChannelState≠healthy / 快照源不可用）= 本 tick
//     无法证明全闲 → 审计 container.idle.blocked 并重置计时（fail-closed）。
//   - 空闲计时在内存 map——评估器重启从零重计（保守：只多等不早收）。
type IdleEvaluator struct {
	creator  *Creator
	source   ActivitySource
	logger   *slog.Logger
	interval time.Duration
	now      func() time.Time

	cycleMu sync.Mutex
	running bool

	stateMu sync.Mutex
	// firstIdleAt 首次观测到全闲的时刻（窗口起点）；删除即重置。
	firstIdleAt map[string]time.Time
	// blockedTicks 连续阻塞 tick 数（审计观测用；转全闲即清零）。
	blockedTicks map[string]int
}

func NewIdleEvaluator(creator *Creator, source ActivitySource, logger *slog.Logger) *IdleEvaluator {
	if logger == nil {
		logger = slog.Default()
	}
	return &IdleEvaluator{
		creator:      creator,
		source:       source,
		logger:       logger,
		interval:     DefaultIdleEvalInterval,
		now:          time.Now,
		firstIdleAt:  make(map[string]time.Time),
		blockedTicks: make(map[string]int),
	}
}

// Run 立即执行一次，然后按 interval 周期执行（镜像 Reconciler.Run：单轮错误
// 只记录，不终止服务；cycleMu 防重叠）。
func (e *IdleEvaluator) Run(ctx context.Context) error {
	if e == nil || e.creator == nil || e.creator.store == nil {
		return errors.New("lifecycle: nil idle evaluator")
	}
	if e.source == nil {
		// 无活动源（stdio 形态）时评估器不可用——由 main 装配侧门控不启动；
		// 此处防御性报错（fail-closed，不静默空转）。
		return errors.New("lifecycle: idle evaluator requires an activity source")
	}
	interval := e.interval
	if interval <= 0 {
		interval = DefaultIdleEvalInterval
	}
	e.runCycle(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			e.runCycle(ctx)
		}
	}
}

func (e *IdleEvaluator) runCycle(ctx context.Context) {
	if !e.beginCycle() {
		e.logger.Debug("skip overlapping idle evaluation cycle")
		return
	}
	defer e.endCycle()
	if err := e.EvaluateOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		e.logger.Error("idle evaluation cycle failed", "err", err)
	}
}

func (e *IdleEvaluator) beginCycle() bool {
	e.cycleMu.Lock()
	defer e.cycleMu.Unlock()
	if e.running {
		return false
	}
	e.running = true
	return true
}

func (e *IdleEvaluator) endCycle() {
	e.cycleMu.Lock()
	e.running = false
	e.cycleMu.Unlock()
}

// EvaluateOnce 评估全部 running 容器一轮；串行即可（每容器仅 DB 读 + 一次快照）。
func (e *IdleEvaluator) EvaluateOnce(ctx context.Context) error {
	listCtx, cancel := context.WithTimeout(ctx, idleListTimeout)
	containers, err := e.creator.store.ListContainers(listCtx)
	cancel()
	if err != nil {
		return err
	}
	for _, snapshot := range containers {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.evaluateContainer(ctx, snapshot)
	}
	return nil
}

func (e *IdleEvaluator) evaluateContainer(ctx context.Context, snapshot storage.Container) {
	id := snapshot.ID
	if snapshot.Status != "running" {
		e.forget(id)
		return
	}
	policyCtx, cancel := context.WithTimeout(ctx, idlePolicyTimeout)
	policy, configured, err := e.creator.store.GetIdlePolicyConfigured(policyCtx, id)
	cancel()
	if err != nil {
		e.logger.Error("idle policy lookup failed", "container", id, "err", err)
		return
	}
	if !configured {
		e.forget(id) // 默认 off：未配置策略的容器不进入评估
		return
	}
	if policy.Exempt {
		e.forget(id)
		return
	}

	actCtx, actCancel := context.WithTimeout(ctx, idleActivityTimeout)
	snap, err := e.source.ActivitySnapshot(actCtx, id)
	actCancel()
	if err != nil {
		// 快照源失败按「无法证明全闲」处理（fail-closed），字段标 activitySource。
		e.recordBlocked(ctx, id, "activitySource")
		return
	}
	if idle, field := snap.Idle(); !idle {
		if field == "" {
			// 活跃（Turns 已知 ≥1 且通道 healthy）——正常状态而非可观测性
			// 缺口：重置计时但不记 blocked 审计（#126 审计语义收窄——此前
			// 以 field:"" 入审计，读者无法区分「活跃」与「无名阻塞」）。
			e.recordActive(id)
			return
		}
		e.recordBlocked(ctx, id, field)
		return
	}
	e.recordIdle(ctx, id, policy.IdleForMinutes)
}

// recordBlocked 阻塞路径：重置计时 + 计数 + 审计（每 tick 留痕，观测「为何
// 迟迟不回收」）。
func (e *IdleEvaluator) recordBlocked(ctx context.Context, id, field string) {
	e.stateMu.Lock()
	delete(e.firstIdleAt, id)
	ticks := e.blockedTicks[id] + 1
	e.blockedTicks[id] = ticks
	e.stateMu.Unlock()
	e.creator.audit("container.idle.blocked", "container:"+id, map[string]any{
		"field": field,
		"tick":  ticks,
	})
}

// recordActive 活跃路径（#126）：与 blocked 同样重置空闲计时（活跃打断连续
// 全闲），但**不产生 blocked 审计**——审计语义收窄为可观测性缺口（turns
// unknown / 通道异常 / 快照源失败），活跃是正常工作状态不是「为何迟迟不
// 回收」的异常原因。连续阻塞计数一并清零（转活跃即离开阻塞段）。
func (e *IdleEvaluator) recordActive(id string) {
	e.stateMu.Lock()
	delete(e.firstIdleAt, id)
	delete(e.blockedTicks, id)
	e.stateMu.Unlock()
}

// recordIdle 全闲路径：首见记窗口起点，窗口期满触发 Release（不持 ops 锁——
// Release 自带锁与状态守卫）。
func (e *IdleEvaluator) recordIdle(ctx context.Context, id string, idleForMinutes int) {
	now := e.now()
	e.stateMu.Lock()
	first, seen := e.firstIdleAt[id]
	if !seen {
		e.firstIdleAt[id] = now
		delete(e.blockedTicks, id)
		e.stateMu.Unlock()
		return
	}
	window := time.Duration(idleForMinutes) * time.Minute
	if now.Sub(first) < window {
		e.stateMu.Unlock()
		return
	}
	delete(e.firstIdleAt, id)
	delete(e.blockedTicks, id)
	e.stateMu.Unlock()

	e.creator.audit("container.idle.triggered", "container:"+id, map[string]any{
		"idleForMinutes": idleForMinutes,
	})
	relCtx, cancel := context.WithTimeout(ctx, idleReleaseTimeout)
	err := e.creator.Release(relCtx, id)
	cancel()
	if err != nil {
		// Release 自带幂等/状态守卫；失败留痕即可（下一 tick 重新评估，窗口
		// 起点已重置 = 保守重计时，不会 60s 内反复打）。
		e.logger.Error("idle release failed", "container", id, "err", err)
	}
}

// forget 清理容器的全部评估状态（非 running / 未配置 / 豁免）。
func (e *IdleEvaluator) forget(id string) {
	e.stateMu.Lock()
	delete(e.firstIdleAt, id)
	delete(e.blockedTicks, id)
	e.stateMu.Unlock()
}
