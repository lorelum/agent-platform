// 浏览器管理会话：短命 HttpOnly cookie + 内存态校验。
//
// 设计边界（issue #328）：不引入 DB 表或后台清理循环；会话只存在于当前
// 控制面进程内，并与 CONTROL_PLANE_TOKEN 的 SHA-256 指纹绑定，因此 token
// 轮换（含进程重启后换 env）会立即令旧会话失效。Bearer 脚本路径完全不变，
// 执行 API 另用 requireExecutionAuth，不受这里影响。
package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	managementSessionCookie = "ap_console_session"
	managementSessionTTL    = 8 * time.Hour
	// 上限防止反复登录导致内存无界增长；超限淘汰最旧会话（无后台循环）。
	maxManagementSessions = 256
)

type managementSession struct {
	createdAt  time.Time
	expiresAt  time.Time
	tokenStamp [32]byte
}

type sessionStore struct {
	mu     sync.Mutex
	byHash map[[32]byte]managementSession
	now    func() time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{byHash: make(map[[32]byte]managementSession), now: time.Now}
}

func (st *sessionStore) clock() time.Time {
	if st.now == nil {
		return time.Now()
	}
	return st.now()
}

// issue 生成不可猜测的会话值；只保存其 SHA-256，进程内不保留原始 cookie 值。
func (st *sessionStore) issue(apiToken string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(value))
	now := st.clock()
	stamp := sha256.Sum256([]byte(apiToken))
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now, stamp)
	if len(st.byHash) >= maxManagementSessions {
		st.evictOldestLocked()
	}
	st.byHash[key] = managementSession{createdAt: now, expiresAt: now.Add(managementSessionTTL), tokenStamp: stamp}
	return value, nil
}

func (st *sessionStore) evictOldestLocked() {
	var oldestKey [32]byte
	var oldest time.Time
	first := true
	for key, sess := range st.byHash {
		if first || sess.createdAt.Before(oldest) {
			oldestKey, oldest, first = key, sess.createdAt, false
		}
	}
	if !first {
		delete(st.byHash, oldestKey)
	}
}

// validate 对摘要做常量时间比较；过期或 token 指纹不匹配的会话当场删除。
func (st *sessionStore) validate(value, apiToken string) bool {
	if value == "" {
		return false
	}
	presented := sha256.Sum256([]byte(value))
	stamp := sha256.Sum256([]byte(apiToken))
	now := st.clock()
	st.mu.Lock()
	defer st.mu.Unlock()
	for key, sess := range st.byHash {
		if subtle.ConstantTimeCompare(key[:], presented[:]) != 1 {
			continue
		}
		if !now.Before(sess.expiresAt) || subtle.ConstantTimeCompare(sess.tokenStamp[:], stamp[:]) != 1 {
			delete(st.byHash, key)
			return false
		}
		return true
	}
	return false
}

func (st *sessionStore) revoke(value string) {
	if value == "" {
		return
	}
	key := sha256.Sum256([]byte(value))
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.byHash, key)
}

func (st *sessionStore) sweepLocked(now time.Time, stamp [32]byte) {
	for key, sess := range st.byHash {
		if !now.Before(sess.expiresAt) || subtle.ConstantTimeCompare(sess.tokenStamp[:], stamp[:]) != 1 {
			delete(st.byHash, key)
		}
	}
}

func (s *Server) sessionCookieToken(r *http.Request) string {
	cookie, err := r.Cookie(managementSessionCookie)
	if err != nil || cookie.Value == "" {
		return ""
	}
	return cookie.Value
}

func (s *Server) validSession(r *http.Request) bool {
	if s.sessions == nil || s.cfg == nil || s.cfg.APIToken == "" {
		return false
	}
	value := s.sessionCookieToken(r)
	return value != "" && s.sessions.validate(value, s.cfg.APIToken)
}

// requireAuth 支持 Authorization: Bearer <CONTROL_PLANE_TOKEN> 与浏览器会话
// cookie 两条路径。cookie 路径的写操作额外要求同源 Origin：跨站请求在进入
// handler 前即失败；无 Origin 的旧式浏览器写请求同样 fail closed。Bearer
// 脚本不要求 Origin，兼容现有客户端。
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg == nil || s.cfg.APIToken == "" {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication is not configured")
			return
		}
		if got := bearerToken(r); got != "" {
			if !constantTimeEq(got, s.cfg.APIToken) {
				writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !s.validSession(r) {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		if unsafeMethod(r.Method) && !sameOrigin(r) {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "cross-origin request rejected")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func unsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	default:
		return true
	}
}

// sameOrigin 只信任实际请求 Host，不读取 X-Forwarded-Host：仓库没有可信
// 代理转发策略，直接接受转发主机头会让攻击者伪造同源判断。scheme 允许
// X-Forwarded-Proto=https（TLS 终止在反代时浏览器 Origin 仍是 https），
// 该头只参与 scheme 比较，不改变 Host 判定。
func sameOrigin(r *http.Request) bool {
	raw := strings.TrimSpace(r.Header.Get("Origin"))
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) && strings.EqualFold(u.Scheme, requestScheme(r))
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	for _, value := range strings.Split(r.Header.Get("X-Forwarded-Proto"), ",") {
		if strings.EqualFold(strings.TrimSpace(value), "https") {
			return "https"
		}
	}
	return "http"
}

func requestHTTPS(r *http.Request) bool {
	return requestScheme(r) == "https"
}

func (s *Server) managementCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     managementSessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid login request")
		return
	}
	// 没有 Origin 的调用是脚本/命令行（不携带浏览器 cookie）；浏览器提交
	// 若带 Origin 必须与当前部署同源，避免跨站登录写入 cookie。
	if r.Header.Get("Origin") != "" && !sameOrigin(r) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "cross-origin request rejected")
		return
	}
	if s.cfg == nil || s.cfg.APIToken == "" || !constantTimeEq(req.Token, s.cfg.APIToken) {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	value, err := s.sessions.issue(s.cfg.APIToken)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "internal server error")
		return
	}
	http.SetCookie(w, s.managementCookie(r, value, int(managementSessionTTL/time.Second)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// handleSession 只用于浏览器启动时探测会话；已由 requireAuth 放行。
func (s *Server) handleSession(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// handleLogout 幂等：即使 cookie 已过期/未知也返回 204 并清除浏览器 cookie。
// 只要请求携带会话 cookie，就必须带同源 Origin（浏览器 DELETE 会发送）；
// 缺失或跨站一律 fail closed，避免第三方页面注销管理会话。无 cookie 的
// 脚本调用仍可清理一个本就不存在的浏览器会话。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	hasCookie := s.sessionCookieToken(r) != ""
	if (hasCookie || r.Header.Get("Origin") != "") && !sameOrigin(r) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "cross-origin request rejected")
		return
	}
	if s.sessions != nil {
		s.sessions.revoke(s.sessionCookieToken(r))
	}
	http.SetCookie(w, s.managementCookie(r, "", -1))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
