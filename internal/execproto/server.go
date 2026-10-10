package execproto

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Result 是路由处理函数的返回值；Server 负责签名。
type Result struct {
	Status int
	Body   []byte
	// Header 为附加（未签名、仅诊断）响应头。
	Header map[string]string
}

// JSONResult 把 v 编为 JSON 响应体。
func JSONResult(status int, v any) Result {
	b, err := json.Marshal(v)
	if err != nil {
		return ErrResult(http.StatusInternalServerError, CodeInternal, "marshal response: "+err.Error(), nil)
	}
	return Result{Status: status, Body: b}
}

// ErrResult 构造 ErrorBody 响应。
func ErrResult(status int, code, msg string, detail map[string]any) Result {
	b, _ := json.Marshal(ErrorBody{Code: code, Message: msg, Detail: detail})
	return Result{Status: status, Body: b}
}

// Route 描述一个端点：仅接受 POST，请求体上限 MaxBody（字节）。
type Route struct {
	MaxBody int64
	Handle  func(r *http.Request, body []byte) Result
}

// Server 是 inputs / collector / fake 共用的签名 HTTP 入口：先校验版本、时间窗与
// 请求签名，通过后才分派到 Route；所有响应（含拒绝）都带响应签名。
type Server struct {
	Key    []byte
	Now    func() time.Time // 默认 time.Now
	Routes map[string]Route
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) reply(w http.ResponseWriter, path, ts string, res Result) {
	w.Header().Set(HeaderVersion, strconv.Itoa(ProtocolVersion))
	w.Header().Set(HeaderTimestamp, ts)
	w.Header().Set(HeaderSignature, SignResponse(s.Key, path, ts, res.Status, res.Body))
	w.Header().Set("Content-Type", "application/octet-stream")
	for k, v := range res.Header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(res.Status)
	_, _ = w.Write(res.Body)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	ts := r.Header.Get(HeaderTimestamp)
	route, known := s.Routes[path]

	limit := int64(1 << 10)
	if known {
		limit = route.MaxBody
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		s.reply(w, path, ts, ErrResult(http.StatusBadRequest, CodeBodyTooLarge, "read body: "+err.Error(), nil))
		return
	}
	if int64(len(body)) > limit {
		s.reply(w, path, ts, ErrResult(http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body exceeds limit", map[string]any{"limit": limit}))
		return
	}

	switch err := VerifyRequest(s.Key, s.now(), r.Header.Get(HeaderVersion), r.Method, path, ts, r.Header.Get(HeaderSignature), body); {
	case err == nil:
	case errors.Is(err, ErrUnsupportedVersion):
		s.reply(w, path, ts, ErrResult(http.StatusBadRequest, CodeUnsupportedVersion, err.Error(), map[string]any{"supported": ProtocolVersion}))
		return
	default:
		s.reply(w, path, ts, ErrResult(http.StatusUnauthorized, CodeUnauthorized, err.Error(), nil))
		return
	}
	if !known {
		s.reply(w, path, ts, ErrResult(http.StatusNotFound, CodeNotFound, "unknown endpoint", nil))
		return
	}
	if r.Method != http.MethodPost {
		s.reply(w, path, ts, ErrResult(http.StatusMethodNotAllowed, CodeNotFound, "POST only", nil))
		return
	}
	s.reply(w, path, ts, route.Handle(r, body))
}
