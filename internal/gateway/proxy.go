package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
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

// DataPlane 是 :8080 常驻入口：三协议 POST 与 GET /v1/models 白名单代理，无调用鉴权。
// 每个请求捕获入口快照，在途请求持旧配置完成。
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

// protocolRoute 是 :8080 与 :8082 共用的协议路由：三个协议的 POST 路径，其余一律拒绝（白名单
// fail-closed，与 control-plane API 的 405 约定有意不同，见 ADR 0003）。
func protocolRoute(method, path string) (Protocol, bool) {
	if method != http.MethodPost {
		return "", false
	}
	switch path {
	case "/v1/responses":
		return ProtocolResponses, true
	case "/v1/chat/completions":
		return ProtocolChat, true
	case "/v1/messages":
		return ProtocolMessages, true
	}
	return "", false
}

// setUpstreamCredential 先删全部入站凭据（Set 而非 Add，杜绝双头），再按协议注入上游凭据：messages 用 x-api-key，其余 Bearer。
func setUpstreamCredential(h http.Header, p Protocol, slot UpstreamSlot) {
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("x-api-key")
	if p == ProtocolMessages {
		h.Set("x-api-key", slot.APIKey)
		return
	}
	h.Set("Authorization", "Bearer "+slot.APIKey)
}

func (dp *DataPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := protocolRoute(r.Method, r.URL.Path)
	models := r.Method == http.MethodGet && r.URL.Path == "/v1/models"
	if !ok && !models {
		writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
		return
	}
	if models {
		var valid bool
		if p, valid = catalogProtocol(r.URL.Query()); !valid {
			writeError(w, http.StatusBadRequest, "invalid_argument", "protocol 须为 responses、chat 或 messages")
			return
		}
	}
	snap := dp.store.Load()
	slot, configured := snap.slot(p)
	if !configured {
		writeError(w, http.StatusServiceUnavailable, "protocol_not_configured", "该协议未配置上游")
		return
	}
	if models && r.URL.Query().Has("protocol") {
		// 只删除网关参数，保留其他参数的原始编码和顺序。
		parts := strings.Split(r.URL.RawQuery, "&")
		kept := parts[:0]
		for _, part := range parts {
			key, _, _ := strings.Cut(part, "=")
			key, _ = url.QueryUnescape(key)
			if key != "protocol" {
				kept = append(kept, part)
			}
		}
		r.URL.RawQuery = strings.Join(kept, "&")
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
	newUpstreamProxy(dp.transport, slot.Origin, func(h http.Header) {
		setUpstreamCredential(h, p, slot)
		if models && p == ProtocolMessages && h.Get("anthropic-version") == "" {
			h.Set("anthropic-version", anthropicVersion)
		}
	}).ServeHTTP(w, r)
}

const proxyBufferSize = 32 << 10

type proxyBufferPool struct{ pool sync.Pool }

var proxyBuffers proxyBufferPool

func (p *proxyBufferPool) Get() []byte {
	if b, ok := p.pool.Get().(*[proxyBufferSize]byte); ok {
		return b[:]
	}
	return make([]byte, proxyBufferSize)
}

func (p *proxyBufferPool) Put(b []byte) {
	if cap(b) == proxyBufferSize {
		p.pool.Put((*[proxyBufferSize]byte)(b[:proxyBufferSize]))
	}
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
		BufferPool:    &proxyBuffers,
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

// writeError / writeJSON：统一 JSON 信封（contracts/http/gateway.yaml Error schema）。
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsonEncode(w, v)
}
