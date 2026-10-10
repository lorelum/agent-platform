package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// DataPlaneOptions：超时参数全部可注入——测试用短值验证语义（Issue #66 验收标准），
// 不真实等待 60/300 秒。Transport 可注入 fake RoundTripper（在途快照/重放计数等测试）。
type DataPlaneOptions struct {
	HeaderTimeout       time.Duration // 等待上游响应头；默认 60s（对齐 ADR 0003）
	DialTimeout         time.Duration // 连接上游超时（TCP 建连）；默认 10s
	TLSHandshakeTimeout time.Duration // TLS 握手超时；默认随 DialTimeout（建连阶段同一预算，评审 R4 F1）
	IdleTimeout         time.Duration // 响应无字节空闲超时；默认 300s（对齐 nginx proxy_read_timeout 语义）；<=0 禁用
	Transport           http.RoundTripper
}

func (o *DataPlaneOptions) applyDefaults() {
	if o.HeaderTimeout <= 0 {
		o.HeaderTimeout = 60 * time.Second
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 10 * time.Second
	}
	// TLS 握手超时必须非零：自定义 Transport 的零值 = 无超时——上游 TCP 通但
	// 不完成握手时，ResponseHeaderTimeout（握手后才起算）无法兜底，请求无限挂起
	if o.TLSHandshakeTimeout <= 0 {
		o.TLSHandshakeTimeout = o.DialTimeout
	}
	if o.IdleTimeout < 0 {
		o.IdleTimeout = 0
	}
}

// DataPlane 是 :8080 数据面：严格白名单代理。
// 每个（方法, 路径）精确匹配的组合各自构造 per-request ReverseProxy，
// Director 闭包捕获请求入口的快照——严格保证「在途请求持旧配置完成」。
type DataPlane struct {
	store     *Store
	transport http.RoundTripper
}

func NewDataPlane(store *Store, opts DataPlaneOptions) *DataPlane {
	return &DataPlane{store: store, transport: newUpstreamTransport(opts)}
}

// newUpstreamTransport 构造上游 RoundTripper（含空闲看门狗），:8080 与 :8082 共用。
func newUpstreamTransport(opts DataPlaneOptions) http.RoundTripper {
	opts.applyDefaults()
	base := opts.Transport
	if base == nil {
		base = &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: opts.DialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   opts.TLSHandshakeTimeout,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: opts.HeaderTimeout,
		}
	}
	return &idleWatchRT{base: base, idle: opts.IdleTimeout}
}

// allowedRoutes 是数据面白名单（其余一律 404——白名单 fail-closed 语义，
// 与 control-plane API 的 405 约定有意不同，见 ADR 0003）。
func allowedRoute(method, path string) bool {
	return (method == http.MethodPost && path == "/v1/responses") ||
		(method == http.MethodGet && path == "/v1/models")
}

func (dp *DataPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !allowedRoute(r.Method, r.URL.Path) {
		writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
		return
	}
	snap := dp.store.Load()
	if snap == nil { // fail-closed 启动后不应出现；防御性拒绝而非裸转
		writeError(w, http.StatusServiceUnavailable, "no_configuration", "无生效配置")
		return
	}
	// 请求体上限：已知 Content-Length 在建立上游请求前拒绝（上游零字节）；
	// 未知长度（chunked/撒谎）由 MaxBytesReader 兜底截断。
	if r.ContentLength > snap.MaxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
		return
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, snap.MaxBodyBytes)
	}
	dp.proxyFor(snap).ServeHTTP(w, r)
}

// proxyFor 构造捕获 snap 的转发器（每请求一个轻量 struct；SSE 长流下开销可忽略）。
func (dp *DataPlane) proxyFor(snap *ConfigSnapshot) http.Handler {
	return newUpstreamProxy(dp.transport, snap.UpstreamOrigin, func(h http.Header) {
		// 凭据重写：丢弃入站凭据（Set 而非 Add，杜绝双 Authorization header）
		h.Del("Authorization")
		h.Del("Proxy-Authorization")
		h.Set("Authorization", "Bearer "+snap.UpstreamAPIKey)
	})
}

// newUpstreamProxy 是 :8080 与 :8082 共用的转发内核：上游 URL = origin-only 基址 +
// 入站 path/query 原样透传（无拼接/补全）；setCredential 负责删除入站凭据并注入上游凭据。
func newUpstreamProxy(rt http.RoundTripper, origin *url.URL, setCredential func(http.Header)) http.Handler {
	return &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = origin.Scheme
			req.URL.Host = origin.Host
			req.Host = origin.Host
			setCredential(req.Header)
		},
		Transport:     rt,
		FlushInterval: -1, // SSE 逐块下发（等价 nginx proxy_buffering off）
		ErrorHandler:  upstreamError,
	}
}

// upstreamError 把上游错误映射为脱敏 JSON（不含 key/URL/上游错误 body）。
// 超时类（net.Error.Timeout / ctx Deadline）→ 504，其余 → 502。
func upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // 客户端已断开：无需（也无法）回写
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, "upstream_timeout", "上游响应超时")
		return
	}
	writeError(w, http.StatusBadGateway, "upstream_unavailable", "上游不可用")
}

// writeError / writeJSON：统一 JSON 信封（openapi/gateway.yaml Error schema）。
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonEncode(w, v)
}
