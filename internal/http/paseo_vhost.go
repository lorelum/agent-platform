// Package http —— paseo vhost 分发器（#127）。
//
// 数据面：CF 橙云（zone 既有 * 通配，边缘证书 Universal SSL）→ Traefik 通配
// ingress（*.<域> → worker-router Service → 本监听，ADR 0012）→ 本 handler
// 按 Host 头把 worker-<hex12>.<域> 的请求反代到对应 worker Service :6767。
// 路由表 = kube-dns，无自维护路由状态：
//   - Service 不存在（purge 后）→ DNS NXDOMAIN → 404
//   - released（Scale 0，endpoints 空）→ 连接拒绝 → 502
//   - 新建/wake → 自动可达，零配置动作
//
// 安全边界：
//   - hostname 标签恒为 worker-[0-9a-f]{12}（容器 ID = ctr-+12hex，newContainerID
//     生成形态）——12 位 hex 与 zone 内任何显式记录结构性不撞；代理目标恒为
//     <cid>.<ns>.svc.cluster.local:6767，目标面封闭（Host 注入无 SSRF 面）
//   - Host 头原样透传（daemon hostnames 白名单依赖，派生见 lifecycle workerSpec）
//   - WebSocket/流式：ReverseProxy 原生 Upgrade 透传 + FlushInterval=-1
//     （交互帧即时下发）
//   - 监听绑 Pod IP（downward API 注入，config 层禁通配地址）仅集群内可达，
//     公网入口为 CF 橙云 → Traefik 443（TLS 终止）；daemon 自带密码鉴权
//     （PASEO_PASSWORD）为最终门禁
package http

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/lifecycle"
)

// paseoTargetPort worker 上 paseo daemon 的 Service 端口。
const paseoTargetPort = "6767"

// paseoVhostDialTimeout 单次拨号 worker Service 的上限（kube-dns 解析含在内）。
const paseoVhostDialTimeout = 5 * time.Second

// PaseoVhost 分发器参数（config 层已完成合法性校验，此处防御性再验域后缀）。
type PaseoVhost struct {
	DomainSuffix string // 一级域，如 lorelum.com；hostname = worker-<hex12>.<suffix>
	Namespace    string // worker Service 所在 namespace（如 agents）
	// TargetFor hex12 → 反代目标（host:port）。nil = 生产模板
	// ctr-<hex12>.<Namespace>.svc.cluster.local:6767（kube-dns 实时解析）。
	// 测试注入用（WS/反代路径不依赖 DNS）。
	TargetFor func(hex12 string) string
}

// targetCtxKey 请求作用域的反代目标（wrapper 计算 → Director 消费）。
type targetCtxKey struct{}

// NewPaseoVhostHandler 构造分发 handler。
func NewPaseoVhostHandler(v PaseoVhost) (http.Handler, error) {
	suffix := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(v.DomainSuffix, "."), "."))
	if suffix == "" {
		return nil, errors.New("paseo vhost: 域后缀为空")
	}
	// 前缀与 lifecycle 白名单派生共用同一常量（PaseoHostnamePrefix）——
	// 分发面与派生面必须同形，白名单才能命中透传的 Host。
	hostRe := regexp.MustCompile(`^` + regexp.QuoteMeta(lifecycle.PaseoHostnamePrefix) + `([0-9a-f]{12})\.` + regexp.QuoteMeta(suffix) + `$`)

	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: paseoVhostDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          50,
		IdleConnTimeout:       60 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			if target, ok := req.Context().Value(targetCtxKey{}).(string); ok && target != "" {
				req.URL.Host = target
			}
		},
		// FlushInterval=-1：立即下发响应字节（WS 帧/流式增量不被缓冲）
		FlushInterval: -1,
		Transport:     transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if isDNSNotFound(err) {
				http.Error(w, "unknown paseo worker", http.StatusNotFound)
				return
			}
			http.Error(w, "paseo worker unreachable", http.StatusBadGateway)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := hostRe.FindStringSubmatch(paseoHostOnly(strings.ToLower(r.Host)))
		if m == nil {
			// 前缀/格式不符（含任意子域扫描流量）：不拨号直接 404
			http.Error(w, "unknown paseo host", http.StatusNotFound)
			return
		}
		target := "ctr-" + m[1] + "." + v.Namespace + ".svc.cluster.local:" + paseoTargetPort
		if v.TargetFor != nil {
			target = v.TargetFor(m[1])
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetCtxKey{}, target)))
	}), nil
}

// paseoHostOnly 剥离 Host 头可能携带的端口（cloudflared 透传原始 Host）。
func paseoHostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// isDNSNotFound DNS 名不存在（Service 已删/从未存在）→ 归一 404；
// 其余（连接拒绝/超时等）→ 502。
func isDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
