package workerbridge

import (
	"bytes"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestIsEmptyTLSHandshakeEOF(t *testing.T) {
	cases := []struct {
		name string
		line string
		want bool
	}{
		{
			name: "ipv4 empty handshake EOF",
			line: "2026/12/17 17:39:37 http: TLS handshake error from 10.244.0.1:34794: EOF\n",
			want: true,
		},
		{
			name: "ipv6 empty handshake EOF",
			line: "2026/12/17 17:39:37 http: TLS handshake error from [::1]:34794: EOF\n",
			want: true,
		},
		{
			name: "unexpected EOF must stay logged",
			line: "2026/12/17 17:39:37 http: TLS handshake error from 10.244.0.1:34794: unexpected EOF\n",
			want: false,
		},
		{
			name: "wrapped error ending with EOF must stay logged",
			line: "2026/12/17 17:39:37 http: TLS handshake error from 10.244.0.1:34794: remote error: EOF\n",
			want: false,
		},
		{
			name: "missing client cert must stay logged",
			line: "2026/12/17 17:39:37 http: TLS handshake error from 10.244.0.1:34794: tls: client didn't provide a certificate\n",
			want: false,
		},
		{
			name: "non-TLS plaintext must stay logged",
			line: "2026/12/17 17:39:37 http: TLS handshake error from 10.244.0.1:34794: tls: first record does not look like a TLS handshake\n",
			want: false,
		},
		{
			name: "ordinary HTTP server error must stay logged",
			line: "2026/12/17 17:39:37 http: panic serving 10.244.0.1:34794: boom\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEmptyTLSHandshakeEOF(tc.line); got != tc.want {
				t.Fatalf("isEmptyTLSHandshakeEOF(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

func TestBridgeServerErrorLogFiltersOnlyEmptyHandshakeEOF(t *testing.T) {
	serverTLS, trustedClient, _, _ := testTLS(t, "probe-filter-pod")
	var captured syncBuffer
	errLog := newBridgeServerErrorLog(&captured)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	srv := &http.Server{
		TLSConfig:         serverTLS,
		ErrorLog:          errLog,
		ReadHeaderTimeout: 2 * time.Second,
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
	}
	defer srv.Close()
	go func() { _ = srv.ServeTLS(listener, "", "") }()

	waitForLog := func(t *testing.T) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if s := captured.String(); s != "" {
				return s
			}
			time.Sleep(10 * time.Millisecond)
		}
		return captured.String()
	}

	// 1. Empty TCP connect + immediate close (kubelet tcpSocket readiness probe): silenced.
	// Follow with a non-TLS plaintext sentinel so we synchronize on the server accept/handshake
	// loop instead of relying solely on a fixed sleep, and assert only the sentinel was logged.
	for range 3 {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	_ = conn.Close()
	if got := waitForLog(t); !strings.Contains(got, tlsHandshakeErrorPrefix) {
		t.Fatalf("expected non-TLS handshake error to be logged, got %q", got)
	} else {
		for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
			if isEmptyTLSHandshakeEOF(line) {
				t.Fatalf("empty TCP probe EOF leaked into log: %q", line)
			}
		}
	}

	// 3. Truncated partial TLS record (unexpected EOF): rejected and logged.
	captured.Reset()
	conn, err = net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte{0x16, 0x03, 0x01, 0x00, 0x40, 0x01, 0x00})
	_ = conn.Close()
	if got := waitForLog(t); !strings.Contains(got, tlsHandshakeErrorPrefix) {
		t.Fatalf("expected truncated TLS handshake error to be logged, got %q", got)
	}

	// 4. Client presenting no client certificate to mTLS server: rejected and logged.
	captured.Reset()
	noCertTLS := trustedClient.Clone()
	noCertTLS.Certificates = nil
	tlsConn, dialErr := tls.Dial("tcp", listener.Addr().String(), noCertTLS)
	if dialErr == nil {
		// TLS 1.3 delivers client-cert failure after handshake on first read/write.
		_, _ = tlsConn.Write([]byte("GET / HTTP/1.1\r\nHost: probe\r\n\r\n"))
		buf := make([]byte, 16)
		_, dialErr = tlsConn.Read(buf)
		_ = tlsConn.Close()
	}
	if dialErr == nil {
		t.Fatal("expected mTLS server to reject client without certificate")
	}
	if got := waitForLog(t); !strings.Contains(got, tlsHandshakeErrorPrefix) {
		t.Fatalf("expected missing client cert handshake error to be logged, got %q", got)
	}

	// 5. Ordinary server ErrorLog entry is never swallowed.
	captured.Reset()
	errLog.Printf("ordinary bridge server diagnostic")
	if got := captured.String(); !strings.Contains(got, "ordinary bridge server diagnostic") {
		t.Fatalf("expected ordinary server error to be logged, got %q", got)
	}
}
