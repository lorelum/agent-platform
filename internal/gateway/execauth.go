package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"
)

// 执行授权登记（ADR 0021 §3 / ADR 0020 决策 4）：只存在于进程内存，
// 不写 Secret、不持久、不回调 CP。网关重启 = 登记全丢 + instanceId 变化。

// 固定上限（不做策略配置，#241）：登记携带的具体限额由 CP 给定，网关只卡上界。
const (
	MaxExecRegistrations    = 4096      // 登记总数（含已撤销、未到期的墓碑）
	MaxExecRequestsLimit    = 10000     // 单执行请求数上限的最大值
	MaxExecConcurrencyLimit = 32        // 单执行并发上限的最大值
	MaxExecModels           = 64        // 单登记授权模型数上限
	MaxExecModelNameLen     = 256       // 模型名长度上限
	MaxExecBufferBytes      = 256 << 20 // :8082 全局在途缓冲字节上限

	// InstanceIDHeader 携带网关实例 ID。/admin/health 的响应体必须保持原结构
	// （旧 CP 的 gatewayclient 严格解码，多一个字段即 bad_response），故走响应头。
	InstanceIDHeader = "X-Gateway-Instance-Id"
)

var (
	ErrExecConflict      = errors.New("execution authorization conflict")
	ErrExecRegistryFull  = errors.New("execution authorization registry full")
	ErrExecInvalid       = errors.New("invalid execution authorization")
	execIDPattern        = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	tokenDigestHexRegexp = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ExecAuthorization 是登记内容（线上结构）。令牌本体不经登记接口，只传 SHA-256 摘要。
type ExecAuthorization struct {
	TokenSHA256   string    `json:"tokenSha256"`
	Protocols     []string  `json:"protocols"`
	Models        []string  `json:"models"`
	MaxRequests   int       `json:"maxRequests"`
	MaxConcurrent int       `json:"maxConcurrent"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

type execEntry struct {
	id        string
	digest    [sha256.Size]byte
	protocols []Protocol
	models    []string
	maxReq    int
	maxConc   int
	expiresAt time.Time

	// 以下由 ExecAuth.mu 保护
	revoked  bool
	used     int
	inflight int
}

// ExecAuthOptions：时钟可注入（测试不真实等待到期）。
type ExecAuthOptions struct {
	Now func() time.Time
}

// ExecAuth 是内存授权登记。
type ExecAuth struct {
	instanceID string
	now        func() time.Time

	mu       sync.Mutex
	byID     map[string]*execEntry
	byDigest map[[sha256.Size]byte]*execEntry
}

// NewExecAuth 生成随机 instanceId（128 bit）。crypto/rand 失败即 panic：
// 无随机源时无法保证重启后 ID 变化，fail-closed。
func NewExecAuth(opts ExecAuthOptions) *ExecAuth {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("instanceId 随机源不可用: %w", err))
	}
	return &ExecAuth{
		instanceID: hex.EncodeToString(b[:]),
		now:        opts.Now,
		byID:       map[string]*execEntry{},
		byDigest:   map[[sha256.Size]byte]*execEntry{},
	}
}

func (a *ExecAuth) InstanceID() string { return a.instanceID }

// validate 校验并规范化登记内容（协议/模型去重排序，便于幂等比较）。
func (a *ExecAuth) validate(id string, in ExecAuthorization) (*execEntry, error) {
	if !execIDPattern.MatchString(id) {
		return nil, fmt.Errorf("%w: execution id 形状非法", ErrExecInvalid)
	}
	if !tokenDigestHexRegexp.MatchString(in.TokenSHA256) {
		return nil, fmt.Errorf("%w: tokenSha256 须为 64 位小写十六进制", ErrExecInvalid)
	}
	e := &execEntry{id: id, maxReq: in.MaxRequests, maxConc: in.MaxConcurrent, expiresAt: in.ExpiresAt.UTC()}
	raw, _ := hex.DecodeString(in.TokenSHA256)
	copy(e.digest[:], raw)
	if len(in.Protocols) == 0 {
		return nil, fmt.Errorf("%w: protocols 不能为空", ErrExecInvalid)
	}
	for _, s := range in.Protocols {
		p, ok := parseProtocol(s)
		if !ok {
			return nil, fmt.Errorf("%w: 未知协议 %q", ErrExecInvalid, s)
		}
		if !slices.Contains(e.protocols, p) {
			e.protocols = append(e.protocols, p)
		}
	}
	slices.Sort(e.protocols)
	if len(in.Models) == 0 || len(in.Models) > MaxExecModels {
		return nil, fmt.Errorf("%w: models 数量须在 1..%d", ErrExecInvalid, MaxExecModels)
	}
	for _, m := range in.Models {
		if m == "" || len(m) > MaxExecModelNameLen {
			return nil, fmt.Errorf("%w: 模型名为空或超过 %d 字节", ErrExecInvalid, MaxExecModelNameLen)
		}
		if !slices.Contains(e.models, m) {
			e.models = append(e.models, m)
		}
	}
	slices.Sort(e.models)
	if in.MaxRequests < 1 || in.MaxRequests > MaxExecRequestsLimit {
		return nil, fmt.Errorf("%w: maxRequests 须在 1..%d", ErrExecInvalid, MaxExecRequestsLimit)
	}
	if in.MaxConcurrent < 1 || in.MaxConcurrent > MaxExecConcurrencyLimit {
		return nil, fmt.Errorf("%w: maxConcurrent 须在 1..%d", ErrExecInvalid, MaxExecConcurrencyLimit)
	}
	if !e.expiresAt.After(a.now()) {
		return nil, fmt.Errorf("%w: expiresAt 已过期", ErrExecInvalid)
	}
	return e, nil
}

func (e *execEntry) sameContent(o *execEntry) bool {
	return e.digest == o.digest && slices.Equal(e.protocols, o.protocols) && slices.Equal(e.models, o.models) &&
		e.maxReq == o.maxReq && e.maxConc == o.maxConc && e.expiresAt.Equal(o.expiresAt)
}

// Register 登记；同 id 同内容幂等。已撤销的条目（保留到到期）一律报冲突：撤销后不能重新登记。
// 返回 ErrExecConflict / ErrExecRegistryFull / ErrExecInvalid。
func (a *ExecAuth) Register(id string, in ExecAuthorization) error {
	e, err := a.validate(id, in)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sweepLocked()
	if cur, ok := a.byID[id]; ok {
		if cur.revoked || !cur.sameContent(e) {
			return fmt.Errorf("%w: execution %q", ErrExecConflict, id)
		}
		return nil
	}
	if owner, ok := a.byDigest[e.digest]; ok {
		return fmt.Errorf("%w: 令牌已属于 execution %q", ErrExecConflict, owner.id)
	}
	if len(a.byID) >= MaxExecRegistrations {
		return ErrExecRegistryFull
	}
	a.byID[id] = e
	a.byDigest[e.digest] = e
	return nil
}

// Revoke 撤销（幂等；未知 id 也成功——重启后 CP 补做撤销不应失败）。
// 条目保留到到期，使同令牌不能重新登记。
func (a *ExecAuth) Revoke(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.byID[id]; ok {
		e.revoked = true
	}
}

// Sweep 清扫已到期的登记，返回清除数。
func (a *ExecAuth) Sweep() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sweepLocked()
}

func (a *ExecAuth) sweepLocked() int {
	now, n := a.now(), 0
	for id, e := range a.byID {
		if !e.expiresAt.After(now) {
			delete(a.byID, id)
			delete(a.byDigest, e.digest)
			n++
		}
	}
	return n
}

// Len 返回当前登记数（含墓碑）。
func (a *ExecAuth) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.byID)
}

// RunSweeper 周期清扫直到 ctx 结束。
func (a *ExecAuth) RunSweeper(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Sweep()
		}
	}
}

// execReject 是拒绝的机器可读结果。
type execReject struct {
	status int
	code   string
	msg    string
}

// lookup 按令牌摘要取条目并校验撤销/到期/协议（ADR 0021 §2 步骤 1-3）。
func (a *ExecAuth) lookup(token string, p Protocol) (*execEntry, *execReject) {
	if token == "" {
		return nil, &execReject{401, "invalid_token", "缺少或无效的执行令牌"}
	}
	digest := sha256.Sum256([]byte(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byDigest[digest]
	if !ok {
		return nil, &execReject{401, "invalid_token", "缺少或无效的执行令牌"}
	}
	if rej := e.stateRejectLocked(a.now()); rej != nil {
		return nil, rej
	}
	if !slices.Contains(e.protocols, p) {
		return nil, &execReject{403, "protocol_not_allowed", "协议不在授权集合内"}
	}
	return e, nil
}

func (e *execEntry) stateRejectLocked(now time.Time) *execReject {
	if e.revoked {
		return &execReject{401, "authorization_revoked", "授权已撤销"}
	}
	if !e.expiresAt.After(now) {
		return &execReject{401, "authorization_expired", "授权已到期"}
	}
	return nil
}

func (e *execEntry) modelAllowed(m string) bool { return slices.Contains(e.models, m) }

// acquire 受理一次请求（ADR 0021 §2 步骤 5-6）：重新校验撤销/到期（lookup 之后、
// 缓冲期间可能发生），请求数与并发都未超限才同时计数；任一超限都不计数。
// 受理即计数——之后上游失败也不退还。返回的 release 在响应结束时调用且只释放并发。
func (a *ExecAuth) acquire(e *execEntry) (release func(), rej *execReject) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rej := e.stateRejectLocked(a.now()); rej != nil {
		return nil, rej
	}
	if e.used >= e.maxReq {
		return nil, &execReject{429, "request_limit_exceeded", "请求数已达授权上限"}
	}
	if e.inflight >= e.maxConc {
		return nil, &execReject{429, "concurrency_limit_exceeded", "并发数已达授权上限"}
	}
	e.used++
	e.inflight++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			e.inflight--
			a.mu.Unlock()
		})
	}, nil
}
