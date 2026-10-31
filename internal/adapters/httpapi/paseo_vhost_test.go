package httpapi

// paseo vhost 分发器测试（#127）：host 校验表驱动（防 SSRF / 不拨号）、
// 反代透传（Host 保真——daemon hostnames 白名单依赖）、WS Upgrade 端到端、
// 错误分级（NXDOMAIN→404 vs 拒绝→502）。目标经 TargetFor 注入，不依赖 DNS。

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testVhostHex = "8ac18cbbc01a"

func newTestVhost(t *testing.T, target func(hex12 string) string) http.Handler {
	t.Helper()
	h, err := NewPaseoVhostHandler(PaseoVhost{
		DomainSuffix: "agent.internal.lorelum.com",
		Namespace:    "agents",
		TargetFor:    target,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// serveVhost 把分发器挂到真实 listener 上（Upgrade 路径需要真连接）。
func serveVhost(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func TestPaseoVhostHostValidation(t *testing.T) {
	// 合法形态全部打到同一个已关端口（502）或 backend；校验层拒绝 = 恰 404
	// 且响应体为校验层文案。逐案断言「是否被校验层拒绝」。
	cases := []struct {
		host        string
		wantBlocked bool
	}{
		{"ctr-8ac18cbbc01a.agent.internal.lorelum.com", false},
		{"CTR-8AC18CBBC01A.AGENT.INTERNAL.LORELUM.COM", false}, // DNS 大小写不敏感（整体 ToLower 后匹配）
		{"ctr-8AC18CBBC01A.agent.internal.lorelum.com", false}, // 同上（hex 大小写归一）
		{"ctr-8ac18cbbc01a.agent.internal.lorelum.com:443", false},
		{"worker-8ac18cbbc01a.agent.internal.lorelum.com", true}, // 旧前缀线（#166 一级化形态）——迁移后拒绝
		{"paseo-8ac18cbbc01a.agent.internal.lorelum.com", true},  // 旧命名线（#139 二级线）全格式——拒绝
		{"paseo-1.agent.internal.lorelum.com", true},             // 旧线显式记录形态（非 12hex）——结构性拒绝
		{"ctr-8ac18cbbc01.agent.internal.lorelum.com", true},     // 11 位
		{"ctr-8ac18cbbc01aa.agent.internal.lorelum.com", true},   // 13 位
		{"ctr-8ac18cbbc01g.agent.internal.lorelum.com", true},    // 非 hex 字符
		{"ctr-8ac18cbbc01a.example.com", true},                   // 域后缀不符
		{"8ac18cbbc01a.agent.internal.lorelum.com", true},        // 缺前缀（裸 hex12；DNS label 数字开头形态亦非法）
		{"anything.else.lorelum.com", true},                      // 扫描流量
		{"", true},
	}
	// 目标恒指向已关闭端口：合法形态 → 502（代理层错误）；被拒形态 → 校验层 404
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := l.Addr().String()
	l.Close()
	h := newTestVhost(t, func(string) string { return closedAddr })

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "http://placeholder/", nil)
		req.Host = tc.host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		blocked := rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "unknown paseo host")
		if blocked != tc.wantBlocked {
			t.Fatalf("host=%q wantBlocked=%v, got code=%d body=%q", tc.host, tc.wantBlocked, rec.Code, rec.Body.String())
		}
	}
}

func TestPaseoVhostRejectsBadConfig(t *testing.T) {
	if _, err := NewPaseoVhostHandler(PaseoVhost{DomainSuffix: "", Namespace: "agents"}); err == nil {
		t.Fatal("空域后缀应报错")
	}
}

func TestPaseoVhostProxiesToTarget(t *testing.T) {
	var gotHost, gotPath, gotMethod string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath, gotMethod = r.Host, r.URL.Path, r.Method
		w.Header().Set("X-Backend", "yes")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	h := newTestVhost(t, func(string) string { return backend.Listener.Addr().String() })
	front := serveVhost(t, h)

	req, err := http.NewRequest(http.MethodPost, front.URL+"/api/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "ctr-" + testVhostHex + ".agent.internal.lorelum.com"
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend") != "yes" {
		t.Fatalf("反代未达 backend: %d %v", resp.StatusCode, resp.Header)
	}
	if gotHost != "ctr-"+testVhostHex+".agent.internal.lorelum.com" {
		t.Fatalf("Host 头未保真透传（daemon hostnames 白名单依赖）: %q", gotHost)
	}
	if gotPath != "/api/health" || gotMethod != http.MethodPost {
		t.Fatalf("路径/方法未透传: %s %s", gotMethod, gotPath)
	}
}

// TestPaseoVhostWebSocketUpgrade WS 透传（paseo daemon 的主通道形态）：
// 101 Switching Protocols 经分发器到达 backend，且升级后的双向字节流可用。
func TestPaseoVhostWebSocketUpgrade(t *testing.T) {
	const echoHello = "hello-through-vhost"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected upgrade", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		// 手写 101（简化 WS 服务端：真实握手密钥校验对本测试非必要——
		// 验证对象是代理层的 Upgrade 透传，不是 WS 协议本身）
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		rw.Flush()
		// 回显一行：证明升级后的字节流双向打通
		line, err := bufio.NewReader(rw).ReadString('\n')
		if err != nil {
			return
		}
		fmt.Fprintf(rw, "echo:%s", line)
		rw.Flush()
	}))
	defer backend.Close()

	h := newTestVhost(t, func(string) string { return backend.Listener.Addr().String() })
	front := serveVhost(t, h)

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: ctr-%s.agent.internal.lorelum.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", testVhostHex)
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("Upgrade 未透传: %q", statusLine)
	}
	// 排空 101 其余响应头
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	// 升级后字节流：发一行收回显
	fmt.Fprintf(conn, "%s\n", echoHello)
	echo, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(echo, echoHello) {
		t.Fatalf("升级后字节流未双向打通: %q", echo)
	}
}

// TestPaseoVhostRefusedIs502 连接拒绝（released 形态：Service 在但 endpoints
// 空）→ 502。NXDOMAIN→404 的真实路径依赖 kube-dns，live 验证覆盖；
// 分类函数单测见 TestIsDNSNotFound。
func TestPaseoVhostRefusedIs502(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	h := newTestVhost(t, func(string) string { return addr })
	req := httptest.NewRequest(http.MethodGet, "http://placeholder/", nil)
	req.Host = "ctr-" + testVhostHex + ".agent.internal.lorelum.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("连接拒绝应 502, got %d", rec.Code)
	}
}

func TestIsDNSNotFound(t *testing.T) {
	if !isDNSNotFound(&net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}) {
		t.Fatal("NXDOMAIN 应判 404 类")
	}
	if isDNSNotFound(&net.DNSError{Err: "timeout", Name: "x"}) {
		t.Fatal("DNS 超时不应判 404 类（应 502）")
	}
	if isDNSNotFound(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host"}}) {
		t.Fatal("非 NotFound 的嵌套 DNS 错误不应判 404 类")
	}
}
