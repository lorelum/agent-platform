package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

func BenchmarkProxyBuffer(b *testing.B) {
	data := make([]byte, 64<<10)
	upstream := execTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	origin := &url.URL{Scheme: "http", Host: "upstream.invalid"}
	for _, mode := range []string{"baseline", "shared"} {
		b.Run(mode, func(b *testing.B) {
			r := httptest.NewRequest("GET", "/", nil)
			w := httptest.NewRecorder()
			w.Body = nil
			b.ReportAllocs()
			for b.Loop() {
				proxy := newUpstreamProxy(upstream, origin, func(http.Header) {}).(*httputil.ReverseProxy)
				if mode == "baseline" {
					proxy.BufferPool = nil
				}
				proxy.ServeHTTP(w, r)
			}
		})
	}
}
