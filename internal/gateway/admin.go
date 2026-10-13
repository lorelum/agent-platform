package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// AdminOptions：探测/缓存参数可注入（测试用短值，不真实等待 8s/30s）。
type AdminOptions struct {
	ReadTimeout    time.Duration // 只读查询总预算；默认15s
	ModelsTimeout  time.Duration // 上游模型单次预算；默认12s
	ProbeTimeout   time.Duration // 上游探测短超时；默认 8s
	HealthTTL      time.Duration // 健康缓存 TTL；默认 30s
	MaxUpdateBytes int64         // PUT 请求体上限；默认 64KiB
	Now            func() time.Time
	Exec           *ExecAuth // 必填：执行授权登记，必须与 :8082 共享同一个实例（否则登记与执行入口分叉）
	Log            *log.Logger
}

func (o *AdminOptions) applyDefaults() {
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 15 * time.Second
	}
	if o.ModelsTimeout <= 0 {
		o.ModelsTimeout = 12 * time.Second
	}
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = 8 * time.Second
	}
	if o.HealthTTL <= 0 {
		o.HealthTTL = 30 * time.Second
	}
	if o.MaxUpdateBytes <= 0 {
		o.MaxUpdateBytes = 64 << 10
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = log.New(io.Discard, "", 0)
	}
}

// AdminPlane 是 :8081 管理面（契约 openapi/gateway.yaml）：
// 除 /healthz 外全部 Bearer admin-token；token 比较走 SHA-256 摘要 + 常量时间。
type AdminPlane struct {
	store        *Store
	opts         AdminOptions
	probeClient  *http.Client
	modelsClient *http.Client
	health       atomic.Pointer[healthEntry]
}

type healthEntry struct {
	generation uint64
	checkedAt  time.Time
	ok         bool
	detail     string
}

// NewAdminPlane 要求 opts.Exec 非 nil：缺失即 panic（fail-closed）。静默自建会让管理面写入的
// 登记对 :8082 不可见，表现为随机 401，且难以定位。
func NewAdminPlane(store *Store, opts AdminOptions) *AdminPlane {
	if opts.Exec == nil {
		panic("gateway: AdminOptions.Exec is required and must be shared with the :8082 execution plane")
	}
	opts.applyDefaults()
	return &AdminPlane{
		store:        store,
		opts:         opts,
		probeClient:  &http.Client{Transport: &http.Transport{Proxy: nil}},
		modelsClient: &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// Handler 手工分发（方法, 路径）精确匹配——注册组合之外（含错误方法）
// 一律 404，与数据面白名单语义保持一致，不使用 ServeMux 的 405 行为。
func (a *AdminPlane) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 实例 ID 走响应头（所有管理面响应）：health/probe 响应体必须保持原结构，
		// 旧 CP 严格解码，多一个字段即 bad_response（#241）。
		w.Header().Set(InstanceIDHeader, a.opts.Exec.InstanceID())
		switch {
		case executionAuthPath(r.URL.Path):
			a.auth(a.handleExecutionAuthorization)(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			a.handleHealthz(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/config":
			a.withProtocol(ProtocolResponses, a.handleGetConfig)(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/admin/config":
			a.withProtocol(ProtocolResponses, a.handlePutConfig)(w, r)
		case strings.HasPrefix(r.URL.Path, "/admin/protocols/"):
			a.routeProtocol(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/health":
			a.auth(a.handleHealth)(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/metrics":
			a.auth(a.handleGetMetrics)(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/admin/probe":
			a.auth(a.handleProbe)(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/upstreams":
			a.withProtocol(ProtocolResponses, a.handleGetUpstreams)(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/upstream-models":
			a.auth(a.handleGetUpstreamModels)(w, r)
		case strings.HasPrefix(r.URL.Path, "/admin/upstreams/"):
			// 预置组三段式：/{alias}（PUT/DELETE，恰一段）与 /{alias}/activate|rename
			// （POST）。后缀式匹配沿用既有语义：形状不合规的别名（含 %2F 穿越）
			// 仍进 handler 拿 400，而不是在这里变成 404。
			switch {
			case r.Method == http.MethodPut && upstreamAliasPathShape(r.URL.Path):
				a.auth(a.handlePutUpstreamGroup)(w, r)
			case r.Method == http.MethodDelete && upstreamAliasPathShape(r.URL.Path):
				a.auth(a.handleDeleteUpstreamGroup)(w, r)
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/activate"):
				alias := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/upstreams/"), "/activate")
				a.auth(func(w http.ResponseWriter, r *http.Request) { a.handleActivateUpstream(w, r, ProtocolResponses, alias) })(w, r)
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rename"):
				a.auth(a.handleRenameUpstreamGroup)(w, r)
			default:
				writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
			}
		default:
			writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
		}
	})
}

// routeProtocol 分发 ADR 0021 §4 的按协议端点：/admin/protocols/{protocol}/config（GET/PUT）、
// /upstreams（GET，按该槽判定 activeAlias）与 /upstreams/{alias}/activate（POST）；
// 未知协议同白名单外 404。
func (a *AdminPlane) routeProtocol(w http.ResponseWriter, r *http.Request) {
	name, sub, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/admin/protocols/"), "/")
	p, ok := parseProtocol(name)
	rest, isUpstream := strings.CutPrefix(sub, "upstreams/")
	alias, isActivate := strings.CutSuffix(rest, "/activate")
	switch {
	case ok && sub == "config" && r.Method == http.MethodGet:
		a.withProtocol(p, a.handleGetConfig)(w, r)
	case ok && sub == "config" && r.Method == http.MethodPut:
		a.withProtocol(p, a.handlePutConfig)(w, r)
	case ok && sub == "upstreams" && r.Method == http.MethodGet:
		a.withProtocol(p, a.handleGetUpstreams)(w, r)
	case ok && r.Method == http.MethodPost && isUpstream && isActivate:
		a.auth(func(w http.ResponseWriter, r *http.Request) { a.handleActivateUpstream(w, r, p, alias) })(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
	}
}

// withProtocol 在路由处固定协议槽（旧端点固定 responses），handler 不从路径推断模式。
func (a *AdminPlane) withProtocol(p Protocol, h func(http.ResponseWriter, *http.Request, Protocol)) http.HandlerFunc {
	return a.auth(func(w http.ResponseWriter, r *http.Request) { h(w, r, p) })
}

func (a *AdminPlane) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.authorized(r) {
			// 统一 401，不区分「没带/带错」；token 值不进日志
			writeError(w, http.StatusUnauthorized, "unauthorized", "缺少或错误的 Bearer admin-token")
			return
		}
		next(w, r)
	}
}

func (a *AdminPlane) authorized(r *http.Request) bool {
	want := a.store.AdminToken()
	if want == "" {
		return false // 未配置 admin token：管理面整体拒绝（fail-closed）
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	return constantTimeEqualString(h[len(prefix):], want)
}

// constantTimeEqualString：两侧先 SHA-256 再常量时间比较——比较时间不随内容/长度泄露。
func constantTimeEqualString(x, y string) bool {
	hx := sha256.Sum256([]byte(x))
	hy := sha256.Sum256([]byte(y))
	return subtle.ConstantTimeCompare(hx[:], hy[:]) == 1
}

// ---- 视图（openapi/gateway.yaml ConfigView / ApiKeyView / HealthView）----

type ApiKeyView struct {
	Configured  bool    `json:"configured"`
	Fingerprint *string `json:"fingerprint"`
}

type ConfigView struct {
	UpstreamBaseURL string              `json:"upstreamBaseURL"`
	ApiKey          ApiKeyView          `json:"apiKey"`
	Generation      uint64              `json:"generation"`
	LoadedAt        time.Time           `json:"loadedAt"`
	Persistence     PersistState        `json:"persistence"`
	Confirmation    *ConfigConfirmation `json:"confirmation,omitempty"`
}

type ConfigConfirmation struct {
	Semantics       string `json:"semantics"`
	ResourceVersion string `json:"resourceVersion"`
}

type HealthView struct {
	Status           string    `json:"status"` // ok | upstream-error
	CheckedAt        time.Time `json:"checkedAt"`
	Cached           bool      `json:"cached"`
	ConfigGeneration uint64    `json:"configGeneration"`
	Detail           string    `json:"detail,omitempty"`
}

// configViewFor 渲染协议槽视图；未配置槽为 upstreamBaseURL="" 且 apiKey.configured=false。
// generation / persistence / confirmation 属于共享快照，三个槽相同。
func configViewFor(snap *ConfigSnapshot, p Protocol, persistence PersistState) ConfigView {
	view := ConfigView{
		Generation:   snap.Generation,
		LoadedAt:     snap.LoadedAt,
		Persistence:  persistence,
		Confirmation: &ConfigConfirmation{Semantics: "persist-first", ResourceVersion: snap.ResourceVersion},
	}
	if slot, ok := snap.slot(p); ok {
		fp := KeyFingerprint(slot.APIKey)
		view.UpstreamBaseURL = slot.Origin.String()
		view.ApiKey = ApiKeyView{Configured: true, Fingerprint: &fp}
	}
	return view
}

// ---- handlers ----

func (a *AdminPlane) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if a.store.Load() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *AdminPlane) handleGetConfig(w http.ResponseWriter, _ *http.Request, p Protocol) {
	snap := a.store.Load()
	if snap == nil {
		writeError(w, http.StatusServiceUnavailable, "no_configuration", "无生效配置")
		return
	}
	writeJSON(w, http.StatusOK, configViewFor(snap, p, a.store.Persist()))
}

func (a *AdminPlane) handlePutConfig(w http.ResponseWriter, r *http.Request, p Protocol) {
	body := http.MaxBytesReader(w, r.Body, a.opts.MaxUpdateBytes)
	raw, err := io.ReadAll(body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
		return
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		// m == nil：顶层 JSON null（Unmarshal 成功但不产生对象）——契约要求请求体
		// 必须是 JSON 对象，null 不是合法的「无字段更新」（PR #67 review S1）
		writeError(w, http.StatusBadRequest, "invalid_argument", "请求体必须是 JSON 对象（顶层 null 不接受）")
		return
	}
	for k := range m {
		if k != "upstreamBaseURL" && k != "apiKey" {
			writeError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("未知字段: %s", k))
			return
		}
	}
	baseURL, apiKey, err := decodeUpdateFields(m, a.store.opts.Matrix)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result, err := a.store.ApplyConfirmed(ctx, p, baseURL, apiKey)
	if err != nil {
		writeApplyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, configViewFor(result.Snapshot, p, result.Persistence))
}

// handleActivateUpstream 处理 /admin/upstreams/{alias}/activate（responses，ADR 0010）与
// /admin/protocols/{protocol}/upstreams/{alias}/activate（ADR 0021）：只接受别名，
// 预置组凭据在 Store 内拷入协议槽——key 值不进日志、不回显。
func (a *AdminPlane) handleActivateUpstream(w http.ResponseWriter, r *http.Request, p Protocol, alias string) {
	if !ValidUpstreamAlias(alias) {
		// 形状不合规（含路径穿越、大写、空别名）——直接 400，不落到 Secret 读取
		writeError(w, http.StatusBadRequest, "invalid_argument", "别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result, err := a.store.ActivateUpstreamAliasConfirmed(ctx, p, alias)
	if err != nil {
		switch {
		case errors.Is(err, ErrUpstreamAliasNotFound):
			writeError(w, http.StatusNotFound, "upstream_alias_not_found", fmt.Sprintf("预置上游组 %q 未定义（Secret 缺少 %s / %s 或值为空）", alias, PresetBaseURLKey(alias), PresetAPIKeyKey(alias)))
		case errors.Is(err, ErrSecretNotFound):
			writeError(w, http.StatusNotFound, "upstream_alias_not_found", "网关配置 Secret 不存在")
		case errors.Is(err, ErrUpstreamConfigInvalid):
			writeError(w, http.StatusBadRequest, "invalid_argument", "预置组取值非法（origin 形状或 key 校验不通过）")
		default:
			writeApplyError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, configViewFor(result.Snapshot, p, result.Persistence))
}

// Errors describe this HTTP operation, not a durable pending state.
func writeApplyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrConfigWriteRejected):
		writeError(w, 503, "config_write_rejected", "配置写入被拒绝；本次候选未发布")
	case errors.Is(err, ErrConfigWriteUnknown):
		writeError(w, 504, "config_write_unknown", "无法确认写入结果；配置可能已变化，请刷新核验")
	case errors.Is(err, ErrConfigPublishFailed):
		writeError(w, 503, "config_publish_failed", "目标已持久化但无法安全发布；保留旧配置")
	case errors.Is(err, ErrConfigApplyTimeout):
		writeError(w, 504, "config_apply_timeout", "配置操作未在期限内开始")
	default:
		writeError(w, 500, "internal", "配置操作失败")
	}
}

// handlePutUpstreamGroup 处理 PUT /admin/upstreams/{alias}（#156）：建/整体替换一组。
// 请求体两个字段都必填（不是字段级合并：单改一个字段时控制台会把另一个现值一并提交，
// 避免"只改一半"的语义）。取值校验走与 /admin/config 同一矩阵；整对值唯一。
func (a *AdminPlane) handlePutUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	alias := upstreamAliasFromPath(r.URL.Path)
	if !ValidUpstreamAlias(alias) {
		writeError(w, http.StatusBadRequest, "invalid_argument", "别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")
		return
	}
	var req struct {
		BaseURL string `json:"baseURL"`
		APIKey  string `json:"apiKey"`
	}
	if err := decodeStrictBody(w, r, a.opts.MaxUpdateBytes, &req, "baseURL", "apiKey"); err != nil {
		return
	}
	if req.BaseURL == "" || req.APIKey == "" {
		// 整体替换语义：两个字段都必填（契约 UpstreamGroupPut required）
		writeError(w, http.StatusBadRequest, "invalid_argument", "baseURL 与 apiKey 都必填（整体替换，不是字段级合并）")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	view, err := a.store.PutUpstreamGroup(ctx, alias, req.BaseURL, req.APIKey)
	if err != nil {
		a.writeUpstreamGroupError(w, err, alias, "写入预置上游组失败")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleDeleteUpstreamGroup 处理 DELETE /admin/upstreams/{alias}（#156）：删该组两键。
// 幂等（existed=false 表示该组此前就不存在）；不触碰生效槽，运行中的上游不受影响。
func (a *AdminPlane) handleDeleteUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	alias := upstreamAliasFromPath(r.URL.Path)
	if !ValidUpstreamAlias(alias) {
		writeError(w, http.StatusBadRequest, "invalid_argument", "别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	existed, err := a.store.DeleteUpstreamGroup(ctx, alias)
	if err != nil {
		a.writeUpstreamGroupError(w, err, alias, "删除预置上游组失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alias": alias, "existed": existed})
}

// handleRenameUpstreamGroup 处理 POST /admin/upstreams/{alias}/rename（#156）：原子改键名。
// 只改名字不改值、不触碰生效槽；profile 引用由控制面编排重绑（网关不管引用）。
func (a *AdminPlane) handleRenameUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/upstreams/"), "/rename")
	if !ValidUpstreamAlias(alias) {
		writeError(w, http.StatusBadRequest, "invalid_argument", "别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")
		return
	}
	var req struct {
		NewAlias string `json:"newAlias"`
	}
	if err := decodeStrictBody(w, r, a.opts.MaxUpdateBytes, &req, "newAlias"); err != nil {
		return
	}
	if req.NewAlias == "" {
		writeError(w, http.StatusBadRequest, "invalid_argument", "newAlias 必填")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	view, err := a.store.RenameUpstreamGroup(ctx, alias, req.NewAlias)
	if err != nil {
		a.writeUpstreamGroupError(w, err, alias, "改名预置上游组失败")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// upstreamAliasFromPath 取 /admin/upstreams/{alias} 的别名段。
func upstreamAliasFromPath(path string) string {
	return strings.TrimPrefix(path, "/admin/upstreams/")
}

// upstreamAliasPathShape：恰为 /admin/upstreams/<一段> 才走 PUT/DELETE（多段留给
// 后缀式路由或默认 404）。别名形状本身仍由 handler 校验（400 语义在这里统一）。
func upstreamAliasPathShape(path string) bool {
	rest := strings.TrimPrefix(path, "/admin/upstreams/")
	return rest != "" && !strings.Contains(rest, "/")
}

// decodeStrictBody 解 JSON 对象到 dst：顶层必须是对象、未知字段拒绝（allowed 白名单）、
// 字段类型由 dst 决定（类型不符即 JSON 解码错误）。组端点的请求体很小，直接整体解码。
func decodeStrictBody(w http.ResponseWriter, r *http.Request, limit int64, dst any, allowed ...string) error {
	body := http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
		return err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", "请求体必须是 JSON 对象（顶层 null 不接受）")
		return errors.New("invalid body")
	}
	ok := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		ok[k] = true
	}
	for k := range m {
		if !ok[k] {
			writeError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("未知字段: %s", k))
			return errors.New("unknown field")
		}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", "字段类型非法（须为字符串）")
		return err
	}
	return nil
}

// writeUpstreamGroupError 把组操作的错误映射到管理面语义（不含任何凭据值）。
func (a *AdminPlane) writeUpstreamGroupError(w http.ResponseWriter, err error, alias, fallback string) {
	switch {
	case errors.Is(err, ErrUpstreamAliasNotFound):
		writeError(w, http.StatusNotFound, "upstream_alias_not_found", fmt.Sprintf("预置上游组 %q 未定义（键缺失或值为空）", alias))
	case errors.Is(err, ErrUpstreamGroupConflict):
		// 冲突报文点名冲突组（别名不是凭据）；具体原因已在错误串里
		writeError(w, http.StatusConflict, "upstream_group_conflict", strings.TrimPrefix(err.Error(), ErrUpstreamGroupConflict.Error()+": "))
	case errors.Is(err, ErrUpstreamConfigInvalid):
		writeError(w, http.StatusBadRequest, "invalid_argument", strings.TrimPrefix(err.Error(), ErrUpstreamConfigInvalid.Error()+": "))
	case errors.Is(err, ErrSecretNotFound):
		writeError(w, http.StatusServiceUnavailable, "no_configuration", "网关配置 Secret 不存在")
	default:
		a.store.log.Printf("gateway: %s（alias=%s）: %s", fallback, alias, truncateErr(err))
		writeError(w, http.StatusInternalServerError, "internal", fallback)
	}
}

// decodeUpdateFields 解出 (baseURL, apiKey) 更新指针。
// 字段级语义（Issue #66 冻结）：absent 或 JSON null = 不修改（nil）；
// 显式空字符串 = 拒绝；非字符串 = 拒绝。
// baseURL 按 store 的目标矩阵校验（与 Secret 侧 buildSnapshot 同一矩阵，ADR 0004）。
func decodeUpdateFields(m map[string]json.RawMessage, matrix UpstreamMatrixPolicy) (*string, *string, error) {
	var baseURL, apiKey *string
	for _, f := range []struct {
		name string
		dst  **string
	}{
		{"upstreamBaseURL", &baseURL},
		{"apiKey", &apiKey},
	} {
		raw, ok := m[f.name]
		if !ok || string(raw) == "null" {
			continue // absent / null = 不修改
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, fmt.Errorf("%s 必须是字符串", f.name)
		}
		if s == "" {
			return nil, nil, fmt.Errorf("%s 不允许显式空字符串（不修改请省略字段或传 null）", f.name)
		}
		*f.dst = &s
	}
	if baseURL != nil {
		if _, err := validateUpstreamOrigin(*baseURL, matrix); err != nil {
			return nil, nil, err
		}
	}
	if apiKey != nil {
		if err := ValidateUpstreamAPIKey(*apiKey); err != nil {
			return nil, nil, err
		}
	}
	return baseURL, apiKey, nil
}

func (a *AdminPlane) handleHealth(w http.ResponseWriter, r *http.Request) {
	e, cached := a.cachedHealth()
	if !cached {
		e = a.probe(r.Context())
		a.health.Store(e)
	}
	a.writeHealth(w, e, cached)
}

// handleGetMetrics —— GET /admin/metrics（#183 P4）：进程内热载健康计数器的
// 只读快照，不含任何配置值/密钥。为「先证据后扩张」提供切换频率、watch
// 稳定性、写回失败率与 relist 静默回滚次数的量化底座。
func (a *AdminPlane) handleGetMetrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.store.Metrics())
}

func (a *AdminPlane) handleProbe(w http.ResponseWriter, r *http.Request) {
	e := a.probe(r.Context())
	a.health.Store(e)
	a.writeHealth(w, e, false)
}

func (a *AdminPlane) writeHealth(w http.ResponseWriter, e *healthEntry, cached bool) {
	view := HealthView{
		CheckedAt:        e.checkedAt,
		Cached:           cached,
		ConfigGeneration: e.generation,
	}
	if e.detail != "" {
		view.Detail = e.detail
	}
	if e.ok {
		view.Status = "ok"
		writeJSON(w, http.StatusOK, view)
		return
	}
	view.Status = "upstream-error"
	writeJSON(w, http.StatusServiceUnavailable, view)
}

// cachedHealth：缓存 key = 配置 generation（配置变更立即失效旧缓存）；
// TTL 内且代数一致才复用（Issue #66）。
func (a *AdminPlane) cachedHealth() (*healthEntry, bool) {
	snap := a.store.Load()
	if snap == nil {
		return nil, false
	}
	e := a.health.Load()
	if e == nil || e.generation != snap.Generation || a.opts.Now().Sub(e.checkedAt) > a.opts.HealthTTL {
		return nil, false
	}
	return e, true
}

// probe 对上游 GET /v1/models 做一次链路探测（与数据面同源拼 URL：origin + 路径）。
// 判定语义（Issue #71 / PR #72 评审 F4 定稿）：health = 链路可达性——
// 拿到任何 HTTP 响应都证明 DNS+TCP+TLS 通；2xx 与 401/403/404 均判 ok
// （/v1/models 是探测路径而非能力证明：上游可不提供它而 /v1/responses 正常），
// 401/403/404 在 detail 说明原因；其余状态码（5xx/其他 4xx）判 upstream-error。
// /v1/responses 的真实可用性以数据面实测为准，不由本探测背书。
// detail 脱敏：不含 key 与完整 URL；完整错误只进服务端日志。
func (a *AdminPlane) probe(ctx context.Context) *healthEntry {
	snap := a.store.Load()
	e := &healthEntry{generation: 0, checkedAt: a.opts.Now()}
	if snap == nil {
		e.detail = "无生效配置"
		return e
	}
	e.generation = snap.Generation
	if snap.Responses == nil {
		e.detail = "responses 槽未配置，未探测"
		return e
	}
	url := snap.Responses.Origin.String() + "/v1/models"

	pctx, cancel := context.WithTimeout(ctx, a.opts.ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		e.detail = "探测请求构造失败"
		return e
	}
	req.Header.Set("Authorization", "Bearer "+snap.Responses.APIKey)
	req.Header.Set("Accept", "application/json")

	resp, err := a.probeClient.Do(req)
	if err != nil {
		e.detail = "上游不可达或探测超时"
		a.opts.Log.Printf("gateway: probe 失败: %s", truncateErr(err))
		return e
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch code := resp.StatusCode; {
	case code/100 == 2:
		e.ok = true
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code == http.StatusNotFound:
		e.ok = true
		e.detail = fmt.Sprintf("链路可达：上游对 /v1/models 返回 HTTP %d（能力探测非 2xx，/v1/responses 可用性以数据面实测为准）", code)
	default:
		e.detail = fmt.Sprintf("上游返回 HTTP %d", code)
	}
	return e
}
