// The private vhost preserves Host and streaming/Upgrade for both resident
// modes. Without central configuration it retains the original DNS routing.
package httpapi

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

// paseoTargetPort worker 上 paseo daemon 的 Service 端口。
const paseoTargetPort = "6767"

// paseoVhostDialTimeout 单次拨号 worker Service 的上限（kube-dns 解析含在内）。
const paseoVhostDialTimeout = 5 * time.Second

// PaseoVhost 分发器参数（config 层已完成合法性校验，此处防御性再验域后缀）。
type PaseoVhost struct {
	DomainSuffix string // 域后缀，多标签（如 agent.internal.lorelum.com）；hostname = ctr-<hex12>.<suffix>
	Namespace    string // worker Service 所在 namespace（如 agents）
	// TargetFor hex12 → 反代目标（host:port）。nil = 生产模板
	// ctr-<hex12>.<Namespace>.svc.cluster.local:6767（kube-dns 实时解析）。
	// 测试注入用（WS/反代路径不依赖 DNS）。
	TargetFor      func(hex12 string) string
	Route          func(context.Context, string) (legacyAddress string, central bool, err error)
	CentralAddress string
}

// targetCtxKey 请求作用域的反代目标（wrapper 计算 → Director 消费）。
type targetCtxKey struct{}

// NewPaseoVhostHandler 构造分发 handler。
func NewPaseoVhostHandler(v PaseoVhost) (http.Handler, error) {
	suffix := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(v.DomainSuffix, "."), "."))
	if suffix == "" {
		return nil, errors.New("paseo vhost: 域后缀为空")
	}
	if v.Route != nil && v.CentralAddress == "" {
		return nil, errors.New("paseo vhost: central address required")
	}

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
		id, ok := paseo.WorkerID(paseoHostOnly(strings.ToLower(r.Host)), suffix)
		if !ok {
			// 前缀/格式不符（含任意子域扫描流量）：不拨号直接 404
			http.Error(w, "unknown paseo host", http.StatusNotFound)
			return
		}
		target := paseo.ServiceDNS(id, v.Namespace) + ":" + paseoTargetPort
		if v.Route != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			address, central, err := v.Route(ctx, id)
			cancel()
			if err != nil {
				status, code := paseoStatus(err)
				if status != http.StatusNotFound {
					status = http.StatusServiceUnavailable
				}
				http.Error(w, code, status)
				return
			}
			if central {
				address = v.CentralAddress
			}
			target = address
		} else if v.TargetFor != nil {
			target = v.TargetFor(strings.TrimPrefix(id, "ctr-"))
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetCtxKey{}, target)))
	}), nil
}

// paseoHostOnly 剥离 Host 头可能携带的端口（反代链路可能透传带端口的 Host）。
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
