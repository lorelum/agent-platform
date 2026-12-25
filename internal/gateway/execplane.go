package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ExecPlaneOptions：上游传输参数与 :8080 同源（复用 DataPlaneOptions）。
// MaxBufferBytes 为 :8082 全局在途缓冲字节上限；<=0 取固定常量 MaxExecBufferBytes。
// Log 非空时仅对 sbx- 前缀的已授权转发输出脱敏访问事件（授权 ID、协议、获准模型、状态码与耗时）。
type ExecPlaneOptions struct {
	DataPlaneOptions
	MaxBufferBytes int64
	Log            *log.Logger
}

// ExecPlane 是 :8082 执行入口（ADR 0021 §2）：三个协议的 POST 路径，逐请求授权校验。
// 数据面路径只依赖进程内登记与配置快照，不调用 CP（CP 离线不影响在途与新请求）。
type ExecPlane struct {
	store     *Store
	auth      *ExecAuth
	transport http.RoundTripper
	log       *log.Logger

	bufMu  sync.Mutex
	bufCap int64
	bufUse int64
}

func NewExecPlane(store *Store, auth *ExecAuth, opts ExecPlaneOptions) *ExecPlane {
	if opts.MaxBufferBytes <= 0 {
		opts.MaxBufferBytes = MaxExecBufferBytes
	}
	return &ExecPlane{
		store:     store,
		auth:      auth,
		transport: newUpstreamTransport(opts.DataPlaneOptions),
		log:       opts.Log,
		bufCap:    opts.MaxBufferBytes,
	}
}

// execStatusWriter observes the HTTP response status without buffering writes
// or interfering with SSE Flush / http.ResponseController.
type execStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *execStatusWriter) WriteHeader(code int) {
	if code >= 200 && w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *execStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func sanitizeLogField(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ' ' {
			return '_'
		}
		return r
	}, s)
}

// bearerOrAPIKey 取执行令牌：Authorization: Bearer 优先，其次 x-api-key。
func bearerOrAPIKey(r *http.Request) string {
	const prefix = "Bearer "
	if h := r.Header.Get("Authorization"); len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return h[len(prefix):]
	}
	return r.Header.Get("x-api-key")
}

func (ep *ExecPlane) reserve(n int64) bool {
	ep.bufMu.Lock()
	defer ep.bufMu.Unlock()
	if ep.bufUse+n > ep.bufCap {
		return false
	}
	ep.bufUse += n
	return true
}

func (ep *ExecPlane) unreserve(n int64) {
	ep.bufMu.Lock()
	ep.bufUse -= n
	ep.bufMu.Unlock()
}

// execUpload transfers ownership of a buffered body to the upstream transport.
// Close may race with Read, including after RoundTrip returns an error.
type execUpload struct {
	plane     *ExecPlane
	reserved  int64
	handedOff bool
	mu        sync.Mutex
	reader    bytes.Reader
}

func (b *execUpload) RoundTrip(req *http.Request) (*http.Response, error) {
	b.handedOff = true
	// ReverseProxy wraps the incoming body in a reader that does not forward
	// Close. Give Transport the buffered body directly so Close ends ownership.
	req.Body = b
	req.GetBody = nil
	return b.plane.transport.RoundTrip(req)
}

func (b *execUpload) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.reader.Read(p)
	if b.reader.Len() == 0 {
		b.releaseLocked()
	}
	return n, err
}

func (b *execUpload) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releaseLocked()
	return nil
}

func (b *execUpload) releaseLocked() {
	if b.reserved != 0 {
		b.reader.Reset(nil)
		b.plane.unreserve(b.reserved)
		b.reserved = 0
	}
}

func reject(w http.ResponseWriter, rej *execReject) { writeError(w, rej.status, rej.code, rej.msg) }

func (ep *ExecPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, ok := protocolRoute(r.Method, r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
		return
	}
	// 1-3：令牌 → 撤销/到期 → 协议
	entry, rej := ep.auth.lookup(bearerOrAPIKey(r), p)
	if rej != nil {
		reject(w, rej)
		return
	}
	snap := ep.store.Load()
	slot, configured := snap.slot(p)
	if !configured {
		writeError(w, http.StatusServiceUnavailable, "protocol_not_configured", "该协议组未配置上游")
		return
	}

	// 4：完整缓冲后解析 model。先按请求体上限（已知长度）或整个上限（未知长度）
	// 预留全局缓冲额度；超出 → 503，上游零触达。
	if r.ContentLength > snap.MaxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
		return
	}
	reserved := snap.MaxBodyBytes
	if r.ContentLength >= 0 {
		reserved = r.ContentLength
	}
	if !ep.reserve(reserved) {
		writeError(w, http.StatusServiceUnavailable, "buffer_limit_exceeded", "执行入口在途缓冲已满")
		return
	}
	upload := &execUpload{plane: ep, reserved: reserved}
	defer func() {
		if !upload.handedOff {
			_ = upload.Close()
		}
	}()

	var body []byte
	if r.Body != nil {
		var err error
		reader := http.MaxBytesReader(w, r.Body, reserved)
		if r.ContentLength < 0 {
			body, err = io.ReadAll(reader)
		} else {
			body = make([]byte, reserved)
			if _, err = io.ReadFull(reader, body); err == nil {
				// Probe the handler body, not the HTTP connection. MaxBytesReader
				// reports any extra byte as a MaxBytesError.
				var extra [1]byte
				_, err = io.ReadFull(reader, extra[:])
				if err == io.EOF {
					err = nil
				}
			}
		}
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
			} else {
				writeError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败")
			}
			return
		}
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || probe.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体不是含 model 字段的 JSON")
		return
	}
	if !entry.modelAllowed(probe.Model) {
		writeError(w, http.StatusForbidden, "model_not_allowed", "模型不在授权集合内")
		return
	}

	// 5-6：请求数 + 并发（受理即计数；并发在响应结束时释放，含客户端断开）
	release, rej := ep.auth.acquire(entry)
	if rej != nil {
		reject(w, rej)
		return
	}
	defer release()

	upload.reader.Reset(body)
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	rw := w
	if ep.log != nil && strings.HasPrefix(entry.id, "sbx-") {
		sw := &execStatusWriter{ResponseWriter: w}
		rw = sw
		start := time.Now()
		defer func() {
			ep.log.Printf("sandbox_exec_forward auth_id=%s protocol=%s model=%s status=%d duration_ms=%d",
				sanitizeLogField(entry.id),
				p,
				sanitizeLogField(probe.Model),
				sw.status,
				time.Since(start).Milliseconds(),
			)
		}()
	}
	newUpstreamProxy(upload, slot.Origin, func(h http.Header) {
		setUpstreamCredential(h, p, slot)
	}).ServeHTTP(rw, r)
}
