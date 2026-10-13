package gatewayclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadPreciseStatusCodeMatrix(t *testing.T) {
	for _, path := range []string{"/admin/upstreams", "/admin/upstream-models"} {
		for _, tc := range []struct {
			status int
			code   string
			want   int
			mapped string
		}{
			{400, "invalid_argument", 400, "invalid_argument"}, {404, "upstream_alias_not_found", 404, "upstream_alias_not_found"},
			{404, "not_found", 502, "gateway_capability_unsupported"}, {401, "unauthorized", 502, "unauthorized"},
			{503, "upstream_not_configured", 503, "upstream_not_configured"}, {503, "upstream_config_unavailable", 503, "upstream_config_unavailable"},
			{504, "upstream_config_timeout", 504, "upstream_config_timeout"}, {504, "upstream_timeout", 504, "upstream_timeout"},
			{502, "upstream_config_invalid", 502, "upstream_config_invalid"}, {502, "upstream_auth_failed", 502, "upstream_auth_failed"},
			{502, "upstream_endpoint_unsupported", 502, "upstream_endpoint_unsupported"}, {502, "upstream_unreachable", 502, "upstream_unreachable"},
			{404, "upstream_auth_failed", 502, ""}, {401, "upstream_auth_failed", 502, ""}, {400, "upstream_alias_not_found", 502, ""},
			{503, "upstream_timeout", 502, ""}, {504, "upstream_not_configured", 502, ""}, {500, "internal", 502, ""},
			{201, "upstream_not_configured", 502, ""}, {502, "new_code", 502, ""},
		} {
			t.Run(path+"/"+tc.code+"/"+http.StatusText(tc.status), func(t *testing.T) {
				wantQuery := ""
				if path == "/admin/upstream-models" {
					wantQuery = "protocol=responses"
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != path || r.URL.RawQuery != wantQuery || r.Header.Get("Authorization") != "Bearer admin-canary" {
						t.Error("wrong request")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"code":"`+tc.code+`","message":"canary-secret-remote-body"}`)
				}))
				defer srv.Close()
				c, err := NewHTTPClient(srv.URL, srv.URL, "admin-canary", srv.Client())
				if err != nil {
					t.Fatal(err)
				}
				if path == "/admin/upstreams" {
					_, err = c.ListUpstreams(context.Background())
				} else {
					_, err = c.FetchUpstreamModels(context.Background(), "", "responses")
				}
				want, mapped := tc.want, tc.mapped
				if path == "/admin/upstreams" && (tc.status == 400 || tc.status == 404 && tc.code == "upstream_alias_not_found" || tc.status == 502 || tc.code == "upstream_timeout") {
					want, mapped = 502, ""
				}
				var e *Error
				if !errors.As(err, &e) || e.Status != want || e.Code != mapped {
					t.Fatalf("got %+v / %v want %d %s", e, err, want, mapped)
				}
				if strings.Contains(err.Error(), "canary") || e.Detail != "" {
					t.Fatalf("leaked error %v", err)
				}
			})
		}
	}
}
func TestReadStrictWholeResponseLimitAndSchema(t *testing.T) {
	valid := `{"groups":[],"activeAlias":null}`
	for _, raw := range []string{"null", `{}`, `{"groups":null,"activeAlias":null}`, `{"groups":[],"activeAlias":null,"apiKey":"canary"}`,
		valid + `{}`, valid + "garbage", valid + strings.Repeat(" ", maxResponseBytes+1-len(valid)),
		`{"groups":[{"alias":"a","baseURL":"https://valid.example"}],"activeAlias":null}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, raw) }))
		c, _ := NewHTTPClient(srv.URL, srv.URL, "token", srv.Client())
		_, err := c.ListUpstreams(context.Background())
		srv.Close()
		var e *Error
		if !errors.As(err, &e) || e.Status != 502 || e.Code != "" {
			t.Fatalf("accepted malformed/oversize %q: %v", raw[:min(len(raw), 100)], err)
		}
	}
	// limit is in bytes including trailing whitespace, not merely JSON token size.
	raw := valid + strings.Repeat(" ", maxResponseBytes-len(valid))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, raw) }))
	defer srv.Close()
	c, _ := NewHTTPClient(srv.URL, srv.URL, "token", srv.Client())
	if _, err := c.ListUpstreams(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type deadlineCaptureRT struct {
	deadline time.Duration
	calls    atomic.Int32
}

func (rt *deadlineCaptureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	d, _ := r.Context().Deadline()
	rt.deadline = time.Until(d)
	if r.URL.Path == "/admin/upstream-models" && r.URL.Query().Get("alias") != "relay-a" {
		return nil, errors.New("query not encoded as query")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"models":[{"id":"m"}]}`))}, nil
}
func TestNewReadTimeoutDoesNotMutateOrInheritOldClientBudget(t *testing.T) {
	for _, oldTimeout := range []time.Duration{15 * time.Second, 5 * time.Millisecond} {
		rt := &deadlineCaptureRT{}
		hc := &http.Client{Transport: rt, Timeout: oldTimeout}
		c, _ := NewHTTPClient("http://gateway-admin:8081", "http://gateway:8080", "token", hc)
		if _, err := c.FetchUpstreamModels(context.Background(), "relay-a", "responses"); err != nil {
			t.Fatal(err)
		}
		if rt.deadline < 19*time.Second || rt.deadline > 20*time.Second || hc.Timeout != oldTimeout {
			t.Fatalf("new budget %s old %s", rt.deadline, hc.Timeout)
		}
		if oldTimeout == 15*time.Second {
			_, _ = c.GetConfig(context.Background())
			if rt.deadline > 15*time.Second || rt.deadline < 14*time.Second {
				t.Fatalf("old path budget changed: %s", rt.deadline)
			}
		}
	}
	// A caller's earlier deadline still wins over the new 20s client budget.
	rt := &deadlineCaptureRT{}
	c, _ := NewHTTPClient("http://gateway-admin:8081", "http://gateway:8080", "token", &http.Client{Transport: rt})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = c.FetchUpstreamModels(ctx, "relay-a", "responses")
	if rt.deadline > time.Second {
		t.Fatal("caller deadline ignored")
	}
	cancel()
	before := rt.calls.Load()
	_, _ = c.ListUpstreams(ctx)
	if rt.calls.Load() != before {
		t.Fatal("canceled request sent")
	}
	unconfigured, _ := NewHTTPClient("http://gateway-admin:8081", "http://gateway:8080", "", &http.Client{Transport: rt})
	_, err := unconfigured.ListUpstreams(context.Background())
	if !errors.Is(err, ErrNotConfigured) || rt.calls.Load() != before {
		t.Fatal("missing token was sent")
	}
}
func TestReadErrorMalformedAndBodyTimeout(t *testing.T) {
	for _, body := range []string{"not JSON", `{"code":"not_found"}`, `{"code":"not_found","message":"x"} trailing`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404); _, _ = io.WriteString(w, body) }))
		c, _ := NewHTTPClient(srv.URL, srv.URL, "token", srv.Client())
		_, err := c.ListUpstreams(context.Background())
		srv.Close()
		var e *Error
		if !errors.As(err, &e) || e.Status != 502 || e.Code != "" {
			t.Fatalf("404 misclassified %v", err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c, _ := NewHTTPClient(srv.URL, srv.URL, "token", srv.Client())
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err := c.ListUpstreams(ctx)
	var e *Error
	if !errors.As(err, &e) || e.Status != 504 {
		t.Fatalf("body timeout: %v", err)
	}
}

// protocol 本地校验：空/未知值不触达网关；合法值带 alias 时 alias 与 protocol 原样转发。
func TestFetchUpstreamModelsValidatesProtocolLocally(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.RawQuery != "alias=corp&protocol=messages" {
			t.Errorf("query %q", r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"models":[{"id":"m"}]}`)
	}))
	defer srv.Close()
	c, err := NewHTTPClient(srv.URL, srv.URL, "admin-canary", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{"", "other", "Chat"} {
		_, err := c.FetchUpstreamModels(context.Background(), "", protocol)
		var e *Error
		if !errors.As(err, &e) || e.Status != 400 || e.Code != "invalid_argument" {
			t.Fatalf("protocol %q: %v", protocol, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid protocol reached gateway")
	}
	if _, err := c.FetchUpstreamModels(context.Background(), "corp", "messages"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("valid query calls=%d", calls.Load())
	}
}
