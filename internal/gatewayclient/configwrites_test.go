package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type configWriteOp struct {
	name, probePath, writePath string
	call                       func(*HTTPClient) (ConfigView, error)
}

// 旧端点（responses）与按协议端点（ADR 0021 §4）共用同一 persist-first 写路径。
var configWriteOps = []configWriteOp{
	{"update", "/admin/config", "/admin/config", func(c *HTTPClient) (ConfigView, error) {
		return c.UpdateConfig(context.Background(), ConfigUpdate{})
	}},
	{"activate", "/admin/config", "/admin/upstreams/corp/activate", func(c *HTTPClient) (ConfigView, error) {
		return c.ActivateUpstream(context.Background(), "corp")
	}},
	{"protocol-update", "/admin/protocols/chat/config", "/admin/protocols/chat/config", func(c *HTTPClient) (ConfigView, error) {
		return c.UpdateProtocolConfig(context.Background(), "chat", ConfigUpdate{})
	}},
	{"protocol-activate", "/admin/protocols/messages/config", "/admin/protocols/messages/upstreams/corp/activate", func(c *HTTPClient) (ConfigView, error) {
		return c.ActivateProtocolUpstream(context.Background(), "messages", "corp")
	}},
}

func TestConfigWriteConfirmationAndErrors(t *testing.T) {
	for _, op := range configWriteOps {
		for _, tc := range []struct {
			name, probe, response string
			status, wantStatus    int
			code                  string
			writes                int
		}{
			{"legacy", `{}`, `{}`, 200, 503, "gateway_capability_unsupported", 0},
			{"old gateway without endpoint", "not_found", `{}`, 200, 503, "gateway_capability_unsupported", 0},
			{"invalid capability", `{"confirmation":{"semantics":"other","resourceVersion":"1"}}`, `{}`, 200, 503, "gateway_capability_unsupported", 0},
			{"malformed capability", `{"confirmation":{"semantics":1,"resourceVersion":"1"}}`, `{}`, 200, 503, "gateway_capability_unsupported", 0},
			{"empty capability", `{"confirmation":{"semantics":"persist-first","resourceVersion":""}}`, `{}`, 200, 503, "gateway_capability_unsupported", 0},
			{"missing success confirmation", "", `{}`, 200, 504, "config_write_unknown", 1},
			{"invalid success confirmation", "", `{"confirmation":{"semantics":"persist-first","resourceVersion":" "}}`, 200, 504, "config_write_unknown", 1},
			{"old accepted", "", `{}`, 202, 504, "config_write_unknown", 1},
			{"rejected", "", `{"code":"config_write_rejected","message":"secret-value"}`, 503, 503, "config_write_rejected", 1},
			{"unknown", "", `{"code":"config_write_unknown","message":"secret-value"}`, 504, 504, "config_write_unknown", 1},
			{"publish", "", `{"code":"config_publish_failed"}`, 503, 503, "config_publish_failed", 1},
			{"queue timeout", "", `{"code":"config_apply_timeout"}`, 504, 504, "config_apply_timeout", 1},
			{"wrong status", "", `{"code":"config_write_unknown"}`, 503, 502, "", 1},
			{"success", "", completeWriteConfigJSON, 200, 0, "", 1},
		} {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				writes := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						if r.URL.Path != op.probePath {
							t.Errorf("probe path=%s want %s", r.URL.Path, op.probePath)
						}
						probe := tc.probe
						switch probe {
						case "":
							probe = `{"confirmation":{"semantics":"persist-first","resourceVersion":"1"}}`
						case "not_found":
							w.WriteHeader(http.StatusNotFound)
							probe = `{"code":"not_found","message":"白名单外路径/方法"}`
						}
						fmt.Fprint(w, probe)
						return
					}
					if r.URL.Path != op.writePath {
						t.Errorf("write path=%s want %s", r.URL.Path, op.writePath)
					}
					writes++
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.response)
				}))
				defer server.Close()
				c, _ := NewHTTPClient(server.URL, server.URL, "fixture", server.Client())
				view, err := op.call(c)
				if tc.wantStatus == 0 {
					if err != nil || view.Generation != 3 || view.Confirmation.ResourceVersion != "2" {
						t.Fatalf("view=%+v err=%v", view, err)
					}
				} else {
					var ge *Error
					if !errors.As(err, &ge) || ge.Status != tc.wantStatus || ge.Code != tc.code || ge.Detail != "" {
						t.Fatalf("err=%+v", err)
					}
				}
				if writes != tc.writes {
					t.Fatalf("writes=%d want=%d", writes, tc.writes)
				}
			})
		}
	}
}

func TestConfigWriteBudgetIncludesProbeAndClonesClient(t *testing.T) {
	for _, op := range configWriteOps {
		t.Run(op.name, func(t *testing.T) {
			var probeDeadline time.Time
			calls := 0
			hc := &http.Client{Timeout: time.Millisecond, Transport: writeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				deadline, ok := r.Context().Deadline()
				if !ok {
					t.Fatal("missing deadline")
				}
				if calls == 1 {
					probeDeadline = deadline
					if remaining := time.Until(deadline); remaining > 20*time.Second || remaining < 19*time.Second {
						t.Fatalf("budget=%v", remaining)
					}
				} else if !deadline.Equal(probeDeadline) {
					t.Fatal("write renewed budget")
				}
				time.Sleep(5 * time.Millisecond)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeWriteConfigJSON)), Header: make(http.Header)}, nil
			})}
			c, _ := NewHTTPClient("http://gateway.test", "http://gateway.test", "fixture", hc)
			if _, err := op.call(c); err != nil {
				t.Fatal(err)
			}
			if hc.Timeout != time.Millisecond || calls != 2 {
				t.Fatalf("timeout=%v calls=%d", hc.Timeout, calls)
			}
		})
	}
}

type writeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f writeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConfigWriteRealHTTPClientTimeoutAndCancellation(t *testing.T) {
	for _, cancelProbe := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelProbe), func(t *testing.T) {
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && cancelProbe {
					<-r.Context().Done()
					return
				}
				if r.Method != "GET" {
					writes.Add(1)
				}
				time.Sleep(10 * time.Millisecond)
				fmt.Fprint(w, completeWriteConfigJSON)
			}))
			defer server.Close()
			hc := server.Client()
			hc.Timeout = time.Millisecond
			c, _ := NewHTTPClient(server.URL, server.URL, "fixture", hc)
			ctx := context.Background()
			if cancelProbe {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 30*time.Millisecond)
				defer cancel()
			}
			_, err := c.UpdateConfig(ctx, ConfigUpdate{})
			if cancelProbe {
				if err == nil || writes.Load() != 0 {
					t.Fatalf("err=%v writes=%d", err, writes.Load())
				}
			} else if err != nil || writes.Load() != 1 {
				t.Fatalf("err=%v writes=%d", err, writes.Load())
			}
			if hc.Timeout != time.Millisecond {
				t.Fatal("shared client mutated")
			}
		})
	}
}

const completeWriteConfigJSON = `{"upstreamBaseURL":"https://api.example.com","apiKey":{"configured":true,"fingerprint":"sha256:fixture"},"generation":3,"loadedAt":"2026-10-04T00:00:00Z","confirmation":{"semantics":"persist-first","resourceVersion":"2"},"persistence":{"status":"synced","resourceVersion":"2","lastError":null}}`

func TestConfigWriteRejectsIncompleteOrContradictorySuccess(t *testing.T) {
	cases := []struct {
		name, field string
		value       any
		remove      bool
	}{
		{"null response", "", nil, false},
		{"minimal old success", "minimal", nil, false},
		{"missing generation", "generation", nil, true},
		{"zero generation", "generation", 0, false},
		{"negative generation", "generation", -1, false},
		{"missing loadedAt", "loadedAt", nil, true},
		{"invalid loadedAt", "loadedAt", "not-time", false},
		{"zero loadedAt", "loadedAt", "0001-01-01T00:00:00Z", false},
		{"missing origin", "upstreamBaseURL", nil, true},
		{"empty origin", "upstreamBaseURL", "", false},
		{"bad scheme", "upstreamBaseURL", "ftp://api.example.com", false},
		{"missing host", "upstreamBaseURL", "https:///", false},
		{"userinfo", "upstreamBaseURL", "https://user@api.example.com", false},
		{"path", "upstreamBaseURL", "https://api.example.com/v1", false},
		{"query", "upstreamBaseURL", "https://api.example.com?x=1", false},
		{"empty query", "upstreamBaseURL", "https://api.example.com?", false},
		{"fragment", "upstreamBaseURL", "https://api.example.com#fragment", false},
		{"empty fragment", "upstreamBaseURL", "https://api.example.com#", false},
		{"missing apiKey", "apiKey", nil, true},
		{"null apiKey", "apiKey", nil, false},
		{"unconfigured apiKey", "apiKey", map[string]any{"configured": false, "fingerprint": "fixture"}, false},
		{"missing configured", "apiKey", map[string]any{"fingerprint": "fixture"}, false},
		{"null fingerprint", "apiKey", map[string]any{"configured": true, "fingerprint": nil}, false},
		{"missing fingerprint", "apiKey", map[string]any{"configured": true}, false},
		{"empty fingerprint", "apiKey", map[string]any{"configured": true, "fingerprint": " "}, false},
		{"missing persistence", "persistence", nil, true},
		{"null persistence", "persistence", nil, false},
		{"pending source", "persistence", map[string]any{"status": "pending", "resourceVersion": "2", "lastError": nil}, false},
		{"failed source", "persistence", map[string]any{"status": "failed", "resourceVersion": "2", "lastError": nil}, false},
		{"missing source version", "persistence", map[string]any{"status": "synced", "lastError": nil}, false},
		{"different source version", "persistence", map[string]any{"status": "synced", "resourceVersion": "3", "lastError": nil}, false},
	}
	for _, activate := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%t/%s", activate, tc.name), func(t *testing.T) {
				var payload map[string]any
				if err := json.Unmarshal([]byte(completeWriteConfigJSON), &payload); err != nil {
					t.Fatal(err)
				}
				if tc.remove {
					delete(payload, tc.field)
				} else {
					payload[tc.field] = tc.value
				}
				var raw []byte
				var err error
				switch tc.field {
				case "":
					raw = []byte(`null`)
				case "minimal":
					raw = []byte(`{"confirmation":{"semantics":"persist-first","resourceVersion":"2"},"generation":3}`)
				default:
					raw, err = json.Marshal(payload)
				}
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						fmt.Fprint(w, completeWriteConfigJSON)
						return
					}
					w.Write(raw)
				}))
				defer server.Close()
				c, _ := NewHTTPClient(server.URL, server.URL, "fixture", server.Client())
				if activate {
					_, err = c.ActivateUpstream(context.Background(), "corp")
				} else {
					_, err = c.UpdateConfig(context.Background(), ConfigUpdate{})
				}
				var ge *Error
				if !errors.As(err, &ge) || ge.Code != "config_write_unknown" || ge.Status != 504 {
					t.Fatalf("err=%v", err)
				}
			})
		}
	}
}

func TestConfigWriteAcceptsOriginWithBareTrailingSlash(t *testing.T) {
	for _, origin := range []string{"https://api.example.com/", "http://api.example.com:3000/"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, strings.Replace(completeWriteConfigJSON, "https://api.example.com", origin, 1))
		}))
		c, _ := NewHTTPClient(server.URL, server.URL, "fixture", server.Client())
		_, err := c.UpdateConfig(context.Background(), ConfigUpdate{})
		server.Close()
		if err != nil {
			t.Fatalf("origin=%s err=%v", origin, err)
		}
	}
}
