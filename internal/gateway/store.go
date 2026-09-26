package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PersistStatus —— 内存配置与 Secret 的一致性状态（管理面可见，Issue #66）。
type PersistStatus string

const (
	PersistSynced  PersistStatus = "synced"
	PersistPending PersistStatus = "pending"
	PersistFailed  PersistStatus = "failed"
)

// PersistState 是当前生效配置的持久化状态。LastError 为非敏感摘要（不含任何值）；
// JSON 标签服务于管理面 ConfigView 直接内嵌（openapi/gateway.yaml Persistence schema）。
type PersistState struct {
	Status          PersistStatus `json:"status"`
	ResourceVersion string        `json:"resourceVersion"`
	LastError       string        `json:"lastError"`
	UpdatedAt       time.Time     `json:"-"`
}

// Metrics —— /admin/metrics 只读快照（#183 P4）：热载健康的事件计数。
// 全部为进程内计数器（重启清零），不含任何配置值/密钥；是「先证据后扩张」
// 决策的数据底座：切换频率、watch 稳定性、写回失败率、relist 静默回滚次数。
type Metrics struct {
	Generation        uint64 `json:"generation"`        // 当前生效快照代数
	SwitchAdmin       uint64 `json:"switchAdmin"`       // 管理面 Apply 引发的配置切换数
	SwitchSecretWatch uint64 `json:"switchSecretWatch"` // watch 流内事件引发的热载数（外部 kubectl patch 等）
	WatchReconnects   uint64 `json:"watchReconnects"`   // watch 断开后重连次数（含 410 立即 relist）
	WatchErrors       uint64 `json:"watchErrors"`       // watch ERROR 事件 + relist 失败次数
	WritebackFailures uint64 `json:"writebackFailures"` // Apply 受理后 Secret 写回失败次数
	RelistOverwrites  uint64 `json:"relistOverwrites"`  // relist 结果覆盖内存次数（P1 分歧的静默回滚观测面）
}

// StoreOptions 注入点：超时/时钟可注入，测试用短值验证语义而不真实等待（Issue #66 验收）。
type StoreOptions struct {
	Log          *log.Logger          // 默认 io.Discard（stderr 由 main 注入）
	Now          func() time.Time     // 默认 time.Now
	MaxBodyBytes int64                // 初始快照请求体上限；<=0 → DefaultMaxBodyBytes
	PatchTimeout time.Duration        // Secret 写回与 relist GET 的单次超时；默认 10s
	BootTimeout  time.Duration        // 初始读取 Secret 的超时；默认 30s（PR #67 review M1）
	BackoffBase  time.Duration        // watch 重连退避基数；默认 500ms
	BackoffMax   time.Duration        // 退避上限；默认 30s
	Matrix       UpstreamMatrixPolicy // 上游目标矩阵；零值 = 生产矩阵（ADR 0004），测试可放宽
}

func (o *StoreOptions) applyDefaults() {
	if o.Log == nil {
		o.Log = log.New(io.Discard, "", 0)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if o.PatchTimeout <= 0 {
		o.PatchTimeout = 10 * time.Second
	}
	if o.BootTimeout <= 0 {
		o.BootTimeout = 30 * time.Second
	}
	if o.BackoffBase <= 0 {
		o.BackoffBase = 500 * time.Millisecond
	}
	if o.BackoffMax <= 0 {
		o.BackoffMax = 30 * time.Second
	}
}

// Store 持有当前生效配置：
//   - 读路径无锁：Load / AdminToken / Persist 全部 atomic；
//   - 写路径单写者 controller goroutine：串行处理 admin apply 与 watch 事件，
//     Secret 成功写入顺序（resourceVersion 序）即生效顺序——LWW 不使用本地时钟（ADR 0003）。
type Store struct {
	secret SecretStore
	opts   StoreOptions
	log    *log.Logger
	now    func() time.Time

	snap       atomic.Pointer[ConfigSnapshot]
	persist    atomic.Pointer[PersistState]
	adminToken atomic.Pointer[string]

	// metrics 计数器（#183 P4）：写点在 controller/watch 两个 goroutine，读点在
	// Metrics()（管理面）——atomic 计数免锁，不参与任何判定逻辑（纯观测）。
	switchAdmin       atomic.Uint64
	switchSecretWatch atomic.Uint64
	watchReconnects   atomic.Uint64
	watchErrors       atomic.Uint64
	writebackFailures atomic.Uint64
	relistOverwrites  atomic.Uint64

	applies chan applyRequest
	events  chan Event

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type applyRequest struct {
	baseURL *string // nil = 不修改（absent / JSON null）
	apiKey  *string
	result  chan applyResult // 容量 1：controller 处理后立即回复，写回异步继续
}

type applyResult struct {
	changed    bool
	generation uint64
	err        error
}

// StartStore 加载初始配置并启动 controller 与 watch 循环。
// fail-closed（Issue #66）：初始 Get 失败或内容非法直接报错——不提供
// 无 key / 非法 URL 的数据面服务。
//
// 生命周期契约（PR #67 review M1）：传入的 ctx 只约束初始读取（内部再包
// opts.BootTimeout 超时）；controller/watch 的运行期生命周期独立、由 Close()
// 终止——调用方在启动完成后取消自己的包装 ctx（如 bootstrap 超时 ctx）
// 不会误杀热载。
func StartStore(ctx context.Context, secret SecretStore, opts StoreOptions) (*Store, error) {
	opts.applyDefaults()
	s := &Store{
		secret:  secret,
		opts:    opts,
		log:     opts.Log,
		now:     opts.Now,
		applies: make(chan applyRequest, 8),
		events:  make(chan Event, 64),
	}

	getCtx, getCancel := context.WithTimeout(ctx, opts.BootTimeout)
	data, rv, err := secret.Get(getCtx)
	getCancel()
	if err != nil {
		return nil, fmt.Errorf("初始读取 Secret 失败: %w", err)
	}
	snap, tok, err := buildSnapshot(data.Fields, 1, opts.MaxBodyBytes, s.now(), opts.Matrix)
	if err != nil {
		return nil, fmt.Errorf("Secret 内容非法（fail-closed）: %w", err)
	}
	s.snap.Store(snap)
	s.adminToken.Store(&tok)
	s.persist.Store(&PersistState{Status: PersistSynced, ResourceVersion: rv, UpdatedAt: s.now()})

	lifetime, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(2)
	go s.runController(lifetime)
	go s.runWatch(lifetime, rv)
	return s, nil
}

// Close 停止 controller 与 watch（幂等性由调用方保证：进程退出路径调用一次）。
func (s *Store) Close() {
	if s.cancel != nil {
		s.cancel()
		s.wg.Wait()
	}
}

// Load 返回当前生效快照（只读；nil 仅在 fail-closed 启动失败时不可能出现后的防御位）。
func (s *Store) Load() *ConfigSnapshot { return s.snap.Load() }

// AdminToken 返回当前 admin token（热载：Secret MODIFIED 生效后立即换新）。
func (s *Store) AdminToken() string {
	if p := s.adminToken.Load(); p != nil {
		return *p
	}
	return ""
}

// Persist 返回当前持久化状态快照。
func (s *Store) Persist() PersistState { return *s.persist.Load() }

// Metrics 返回热载健康计数快照（#183 P4；纯观测，不含配置值）。
func (s *Store) Metrics() Metrics {
	gen := uint64(0)
	if snap := s.snap.Load(); snap != nil {
		gen = snap.Generation
	}
	return Metrics{
		Generation:        gen,
		SwitchAdmin:       s.switchAdmin.Load(),
		SwitchSecretWatch: s.switchSecretWatch.Load(),
		WatchReconnects:   s.watchReconnects.Load(),
		WatchErrors:       s.watchErrors.Load(),
		WritebackFailures: s.writebackFailures.Load(),
		RelistOverwrites:  s.relistOverwrites.Load(),
	}
}

// Apply 提交一次配置变更（管理面 PUT）。baseURL/apiKey 为 nil 表示不修改该字段；
// 值已由 handler 按 400 语义校验，controller 侧防御性复验（失败 = 内部错误）。
func (s *Store) Apply(ctx context.Context, baseURL, apiKey *string) (changed bool, generation uint64, err error) {
	req := applyRequest{baseURL: baseURL, apiKey: apiKey, result: make(chan applyResult, 1)}
	select {
	case s.applies <- req:
	case <-ctx.Done():
		return false, 0, fmt.Errorf("apply 提交超时/取消: %w", ctx.Err())
	}
	select {
	case r := <-req.result:
		return r.changed, r.generation, r.err
	case <-ctx.Done():
		return false, 0, fmt.Errorf("apply 处理超时/取消: %w", ctx.Err())
	}
}

// ActivateUpstreamAlias 把预置组 upstream-<alias>-base-url / -api-key 拷入生效槽
// （ADR 0010）：只接受别名，凭据值只在网关进程与 Secret 之间流转。读取失败/键缺失
// 返回 ErrUpstreamAliasNotFound；写回走与 PUT /admin/config 相同的 Apply 语义
// （幂等比对、generation 递增、异步写回 Secret）。
func (s *Store) ActivateUpstreamAlias(ctx context.Context, alias string) (changed bool, generation uint64, err error) {
	if !ValidUpstreamAlias(alias) {
		return false, 0, fmt.Errorf("非法上游别名（须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$）")
	}
	// 预置组必须现读 Secret：内存快照只持有生效槽（预置组变化不需要热载）。
	getCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	data, _, err := s.secret.Get(getCtx)
	if err != nil {
		return false, 0, fmt.Errorf("读取预置上游组: %w", err)
	}
	baseURL := strings.TrimSpace(string(data.Fields[PresetBaseURLKey(alias)]))
	apiKey := strings.TrimSpace(string(data.Fields[PresetAPIKeyKey(alias)]))
	if baseURL == "" || apiKey == "" {
		return false, 0, fmt.Errorf("%w: %s", ErrUpstreamAliasNotFound, alias)
	}
	// 先就地校验再进 Apply：预置组取值非法要能与管理面 400 对上（Apply 内还会再校验一次，
	// 同一矩阵同一函数，无第二套规则）。
	if _, err := validateUpstreamOrigin(baseURL, s.opts.Matrix); err != nil {
		return false, 0, fmt.Errorf("%w: origin 校验不过", ErrUpstreamConfigInvalid)
	}
	if err := ValidateUpstreamAPIKey(apiKey); err != nil {
		return false, 0, fmt.Errorf("%w: key 校验不过", ErrUpstreamConfigInvalid)
	}
	return s.Apply(ctx, &baseURL, &apiKey)
}

func (s *Store) setPersist(st PersistState) { s.persist.Store(&st) }

func (s *Store) runController(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-s.applies:
			s.handleApply(ctx, req)
		case ev := <-s.events:
			s.handleEvent(ev)
		}
	}
}

// handleApply：幂等比对 → 原子替换内存 → 立即回复（202/pending 语义在 handler）→
// 同步写回 Secret。写回在 controller 内串行执行：多次 PUT 的 Secret 写入顺序
// 与受理顺序一致；「最后写入 Secret 成功的配置获胜」由 resourceVersion 序保证。
//
// 同值收敛语义（#183 P1）：幂等跳过只在 persistence=synced 时成立。写回失败后
// 内存=新值、Secret=旧值，同值重提必须强制重发 patch（不推进 generation——配置
// 内容未变），否则用户的「重试保存」永远命中跳过，分歧只能等 Pod 重启或 relist
// 把生效配置静默回滚到旧值。
func (s *Store) handleApply(ctx context.Context, req applyRequest) {
	cur := s.snap.Load()
	if cur == nil { // fail-closed 启动后不可能；防御性显式 signalling
		req.result <- applyResult{err: errors.New("no active snapshot")}
		return
	}
	// 先规范化再比对幂等（ADR 0004）：显式 :443 与裸 host 等价——等价写法
	// 视作无变化（不递增 generation），Secret 写回也收敛到规范形。
	origin := cur.UpstreamOrigin
	if req.baseURL != nil {
		o, err := validateUpstreamOrigin(*req.baseURL, s.opts.Matrix)
		if err != nil {
			req.result <- applyResult{err: err}
			return
		}
		origin = o
	}
	newKey := cur.UpstreamAPIKey
	if req.apiKey != nil {
		newKey = *req.apiKey
	}
	if err := ValidateUpstreamAPIKey(newKey); err != nil {
		req.result <- applyResult{err: err}
		return
	}
	sameValue := origin.String() == cur.UpstreamOrigin.String() && newKey == cur.UpstreamAPIKey
	if sameValue && s.Persist().Status == PersistSynced {
		// 幂等：不递增 generation、不触发 Secret patch（Issue #66）
		req.result <- applyResult{changed: false, generation: cur.Generation}
		return
	}
	changed := !sameValue
	gen := cur.Generation
	if changed {
		gen = cur.Generation + 1
		next := &ConfigSnapshot{
			Generation:     gen,
			UpstreamOrigin: origin,
			UpstreamAPIKey: newKey,
			MaxBodyBytes:   cur.MaxBodyBytes,
			LoadedAt:       s.now(),
		}
		s.snap.Store(next)
		s.auditLog("admin", next)
		s.switchAdmin.Add(1)
	}
	prev := s.Persist()
	s.setPersist(PersistState{
		Status:          PersistPending,
		ResourceVersion: prev.ResourceVersion,
		UpdatedAt:       s.now(),
	})
	req.result <- applyResult{changed: changed, generation: gen}

	// 写回（受 PatchTimeout 约束；controller 在此期间不处理后续输入——保序的代价）。
	// sameValue 时这是收敛重试：patch 的就是当前生效值，成功即修复内存/Secret 分歧。
	// 不带 resourceVersion 前置条件（空串）——生效槽走 LWW 语义（ADR 0003：
	// 以 Secret 成功写入顺序为准），且 P1 的收敛重发不能被并发外部写卡死。
	patchCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	newRV, err := s.secret.Patch(patchCtx, map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte(origin.String()),
		SecretKeyUpstreamAPIKey:  []byte(newKey),
	}, nil, "")
	if err != nil {
		if ctx.Err() != nil {
			return // 停机中，不再改状态
		}
		s.setPersist(PersistState{
			Status:          PersistFailed,
			ResourceVersion: prev.ResourceVersion,
			LastError:       truncateErr(err),
			UpdatedAt:       s.now(),
		})
		s.writebackFailures.Add(1)
		s.log.Printf("gateway: admin apply 写回 Secret 失败: %s", truncateErr(err))
		return
	}
	s.setPersist(PersistState{
		Status:          PersistSynced,
		ResourceVersion: newRV,
		UpdatedAt:       s.now(),
	})
}

// handleEvent 处理 watch 事件（含 relist 合成的 MODIFIED）。
// 顺序语义（PR #67 review M3，ADR 0003「以 Secret 成功写入顺序为准」）：
//   - resourceVersion 是 apiserver 的 opaque 值——只作游标保存/回传/展示，
//     不做任何数值或字典序比较；
//   - 同一 watch 流内事件按到达顺序处理（apiserver 保证流内有序）；
//   - 自身写回的 echo / 无变化重放按「字段内容与当前快照一致」去重；
//   - relist（单对象 GET）结果就是当前真值，无条件走统一应用路径。
func (s *Store) handleEvent(ev Event) {
	switch ev.Type {
	case EventBookmark:
		// 只推进 opaque 游标（供 watch 续传），状态不变
		p := s.Persist()
		p.ResourceVersion = ev.RV
		p.UpdatedAt = s.now()
		s.setPersist(p)
		return
	case EventDeleted:
		p := s.Persist()
		p.Status = PersistFailed
		p.LastError = "Secret 已删除：数据面持 last-known-good 继续服务"
		p.UpdatedAt = s.now()
		s.setPersist(p)
		s.log.Printf("gateway: secret watch DELETED（rv=%s），保留 last-known-good", ev.RV)
		return
	case EventError:
		p := s.Persist()
		p.Status = PersistFailed
		if ev.Reason == "" {
			ev.Reason = "watch ERROR 事件"
		}
		p.LastError = truncateString(ev.Reason, 200)
		p.UpdatedAt = s.now()
		s.setPersist(p)
		s.watchErrors.Add(1)
		return
	case EventAdded, EventModified:
		// 统一路径，见下
	default:
		// 未知类型不静默吞（ADR 0003）：记录后保持现状，由实现层保证只发五类
		s.log.Printf("gateway: secret watch 未知事件类型 %q（忽略内容，保持现状）", ev.Type)
		return
	}

	cur := s.snap.Load()
	if sameSecretContent(cur, s.AdminToken(), ev.Data.Fields, s.opts.Matrix) {
		// echo / 无变化重放 / 运维补写与内存一致的正确值：Secret 与内存一致
		// 即已同步——无论此前是 pending（自身写回确认）还是 failed（写回失败后
		// 运维补写收敛、删除/坏内容后恢复原值），统一转 synced、清错误并推进
		// opaque 游标（否则 lastError 滞留、游标不前进影响 watch 续传）
		p := s.Persist()
		p.Status = PersistSynced
		p.ResourceVersion = ev.RV
		p.LastError = ""
		p.UpdatedAt = s.now()
		s.setPersist(p)
		return
	}
	snap, tok, err := buildSnapshot(ev.Data.Fields, cur.Generation+1, cur.MaxBodyBytes, s.now(), s.opts.Matrix)
	if err != nil {
		p := s.Persist()
		p.Status = PersistFailed
		p.LastError = truncateString("Secret 内容非法: "+err.Error(), 200)
		p.UpdatedAt = s.now()
		s.setPersist(p)
		s.log.Printf("gateway: secret watch 内容非法（保留 last-known-good）: %s", p.LastError)
		return
	}
	s.snap.Store(snap)
	s.adminToken.Store(&tok)
	s.auditLog("secret-watch", snap)
	s.switchSecretWatch.Add(1)
	if ev.Relist {
		// relist 收敛覆盖内存（#183 P4 观测面）：典型场景 = 写回失败后重连，
		// Secret 旧值静默回滚生效配置——auditLog 有痕但 persistence 只显 synced
		s.relistOverwrites.Add(1)
	}
	p := s.Persist()
	p.Status = PersistSynced
	p.ResourceVersion = ev.RV // opaque 游标
	p.LastError = ""
	p.UpdatedAt = s.now()
	s.setPersist(p)
}

// sameSecretContent —— echo/重放去重判据：字段内容与当前生效配置一致
// （URL 经 origin-only 规范化后比较，容忍裸尾斜杠、显式 :443 等等价写法；
// key/admin-token 按原始字节精确比较）。不依赖 resourceVersion（opaque，不得比较）。
func sameSecretContent(cur *ConfigSnapshot, adminToken string, fields map[string][]byte, matrix UpstreamMatrixPolicy) bool {
	if string(fields[SecretKeyUpstreamAPIKey]) != cur.UpstreamAPIKey {
		return false
	}
	if string(fields[SecretKeyAdminToken]) != adminToken {
		return false
	}
	base := string(fields[SecretKeyUpstreamBaseURL])
	if base == cur.UpstreamOrigin.String() {
		return true
	}
	u, err := validateUpstreamOrigin(base, matrix)
	return err == nil && u.String() == cur.UpstreamOrigin.String()
}

// auditLog 记录一次上游配置生效（ADR 0004 审计要求）：来源（admin API /
// secret-watch）、目标 host、key 指纹、generation。只落 host 与非可逆指纹——
// 绝不落明文 key 或完整 URL。记录点 = 内存快照切换（generation 推进）：
// 即使后续 Secret 写回失败（last-known-good 语义），该配置也已在数据面生效，
// 生效事实必须留痕。
func (s *Store) auditLog(source string, snap *ConfigSnapshot) {
	s.log.Printf("gateway: 上游配置变更生效 source=%s upstream=%s key=%s generation=%d",
		source, snap.UpstreamOrigin.Host, KeyFingerprint(snap.UpstreamAPIKey), snap.Generation)
}

// runWatch：watch 循环——断开退避重连（上限+jitter；watch 周期健康存活
// ≥ 当前退避则回基，快速失败单调增长），410 立即 relist；
// relist 用单对象 GET，结果作为 MODIFIED 事件进 controller 统一裁决；
// GET 404 转译为 DELETED。
func (s *Store) runWatch(ctx context.Context, sinceRV string) {
	defer s.wg.Done()
	rv := sinceRV
	backoff := s.opts.BackoffBase
	for {
		if ctx.Err() != nil {
			return
		}
		watchStart := s.now()
		err := s.secret.Watch(ctx, rv, s.events)
		if ctx.Err() != nil {
			return
		}
		s.watchReconnects.Add(1)
		if errors.Is(err, ErrWatchGone) {
			backoff = s.opts.BackoffBase // 410：不退避，立即 relist
		} else {
			// 健康存活 ≥ 当前退避 = 非快速失败循环：本次断开视为新故障，
			// 退避回基。常规 watch 轮换（apiserver 40-60min EOF，live 实测）
			// 不该按进程年龄累积恢复延迟——那会把配置热载的不可观测窗口
			// 放大到 BackoffMax（#205 审阅）。存活 < backoff 的快速失败
			// 维持增长语义：无条件回基会把错误循环退化成 base 热轮询。
			if healthy := s.now().Sub(watchStart); healthy >= backoff {
				backoff = s.opts.BackoffBase
			}
			// 日志只打错误串本身（截断保行长上限）。内容安全由 SecretStore 实现方
			// 的「错误内容无关」不变式保证（k8srest 回归测试钉住，#183 P0）——
			// truncateString 是截断不是脱敏，不能依赖它兜底。
			s.log.Printf("gateway: secret watch 断开（%s），%v 后重连", truncateString(fmt.Sprint(err), 200), backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = nextBackoff(backoff, s.opts.BackoffMax)
		}

		getCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
		data, newRV, err := s.secret.Get(getCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, ErrSecretNotFound) {
				select {
				case s.events <- Event{Type: EventDeleted, RV: newRV}:
				case <-ctx.Done():
					return
				}
				continue
			}
			p := s.Persist()
			p.Status = PersistFailed
			p.LastError = truncateString("relist 失败: "+err.Error(), 200)
			p.UpdatedAt = s.now()
			s.setPersist(p)
			s.watchErrors.Add(1)
			continue
		}
		rv = newRV
		select {
		case s.events <- Event{Type: EventModified, RV: newRV, Data: data, Relist: true}:
		case <-ctx.Done():
			return
		}
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		next = max
	}
	jitter := 0.8 + 0.4*rand.Float64() // ±20%
	d := time.Duration(float64(next) * jitter)
	if d > max {
		d = max
	}
	if d < 0 {
		d = cur
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	return truncateString(err.Error(), 200)
}
