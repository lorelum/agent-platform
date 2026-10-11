package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

// mutator 是可改写请求/响应的 RoundTripper，用来模拟链路上的篡改。
type mutator struct {
	base http.RoundTripper
	req  func(*http.Request)
	resp func(*http.Response)
}

func (m *mutator) RoundTrip(r *http.Request) (*http.Response, error) {
	if m.req != nil {
		r = r.Clone(r.Context())
		m.req(r)
	}
	resp, err := m.base.RoundTrip(r)
	if err == nil && m.resp != nil {
		m.resp(resp)
	}
	return resp, err
}

func newFake(t *testing.T, setup func(*Fake)) (*Fake, *Client) {
	t.Helper()
	f := NewFake(testKey, nil)
	if setup != nil {
		setup(f)
	}
	f.Start()
	t.Cleanup(f.Close)
	return f, f.Client()
}

func withMutator(c *Client, m *mutator) {
	m.base = c.HTTP.Transport
	if m.base == nil {
		m.base = http.DefaultTransport
	}
	c.HTTP = &http.Client{Transport: m}
}

func TestRoundTripSucceeds(t *testing.T) {
	f, c := newFake(t, func(f *Fake) {
		f.OnStop = func() Result { return JSONResult(200, StopResponse{Killed: 3, Remaining: []int{}}) }
	})
	got, err := c.Stop(context.Background())
	if err != nil || got.Killed != 3 {
		t.Fatalf("Stop = %+v, %v", got, err)
	}
	if calls := f.Calls(); len(calls) != 1 || calls[0] != PathStop {
		t.Fatalf("calls = %v", calls)
	}
}

func TestTamperedRequestBodyRejected(t *testing.T) {
	f, c := newFake(t, nil)
	withMutator(c, &mutator{req: func(r *http.Request) {
		r.Body = io.NopCloser(bytes.NewReader([]byte("tampered")))
		r.ContentLength = int64(len("tampered"))
	}})
	_, err := c.Inputs(context.Background(), []byte("original"))
	if !IsStatus(err, 401, CodeUnauthorized) {
		t.Fatalf("err = %v, want 401 unauthorized", err)
	}
	if len(f.Calls()) != 0 {
		t.Fatalf("handler ran for tampered request: %v", f.Calls())
	}
}

func TestTamperedRequestPathRejected(t *testing.T) {
	f, c := newFake(t, nil)
	withMutator(c, &mutator{req: func(r *http.Request) { r.URL.Path = PathDone }})
	// 服务端按被改写的路径验签失败；其 401 响应也按改写路径签名，客户端验签同样失败。
	if _, err := c.Stop(context.Background()); err == nil {
		t.Fatal("path-tampered request accepted")
	}
	if len(f.Calls()) != 0 {
		t.Fatalf("handler ran: %v", f.Calls())
	}
}

func TestExpiredTimestampRejected(t *testing.T) {
	for name, skew := range map[string]time.Duration{"past": -(MaxClockSkew + time.Minute), "future": MaxClockSkew + time.Minute} {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t, nil)
			c.Now = func() time.Time { return time.Now().Add(skew) }
			if _, err := c.Stop(context.Background()); !IsStatus(err, 401, CodeUnauthorized) {
				t.Fatalf("err = %v, want 401", err)
			}
			if len(f.Calls()) != 0 {
				t.Fatalf("handler ran: %v", f.Calls())
			}
		})
	}
}

func TestMissingRequestSignatureRejected(t *testing.T) {
	f, c := newFake(t, nil)
	withMutator(c, &mutator{req: func(r *http.Request) { r.Header.Del(HeaderSignature) }})
	if _, err := c.Stop(context.Background()); !IsStatus(err, 401, CodeUnauthorized) {
		t.Fatalf("err = %v, want 401", err)
	}
	if len(f.Calls()) != 0 {
		t.Fatalf("handler ran: %v", f.Calls())
	}
}

func TestWrongKeyRejected(t *testing.T) {
	_, c := newFake(t, nil)
	c.Key = []byte("another-key-another-key-another!")
	// 服务端拒绝；其 401 用服务端密钥签名，错误密钥的客户端无法验签，同样视为失败。
	if _, err := c.Stop(context.Background()); err == nil {
		t.Fatal("wrong-key request accepted")
	}
}

func TestResponseTamperingRejected(t *testing.T) {
	cases := map[string]func(*http.Response){
		"body": func(r *http.Response) {
			r.Body = io.NopCloser(bytes.NewReader([]byte(`{"killed":999,"remaining":[]}`)))
		},
		"status": func(r *http.Response) { r.StatusCode = 202 },
		"missing signature": func(r *http.Response) {
			r.Header.Del(HeaderSignature)
		},
		"timestamp": func(r *http.Response) {
			r.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix()-1, 10))
		},
		"signature": func(r *http.Response) {
			r.Header.Set(HeaderSignature, SignResponse(testKey, PathStop, "1", 200, nil))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, c := newFake(t, nil)
			withMutator(c, &mutator{resp: mutate})
			_, err := c.Stop(context.Background())
			if err == nil {
				t.Fatal("tampered response accepted")
			}
			if !errors.Is(err, ErrBadSignature) && !errors.Is(err, ErrMissingSignature) {
				t.Fatalf("err = %v, want signature error", err)
			}
		})
	}
}

func TestResponseSignatureBindsPathTimestampStatusBody(t *testing.T) {
	body := []byte(`{"ok":true}`)
	sig := SignResponse(testKey, PathStop, "100", 200, body)
	if err := VerifyResponse(testKey, PathStop, "100", "100", 200, body, sig); err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	for name, fn := range map[string]func() error{
		"path":      func() error { return VerifyResponse(testKey, PathCollect, "100", "100", 200, body, sig) },
		"status":    func() error { return VerifyResponse(testKey, PathStop, "100", "100", 409, body, sig) },
		"body":      func() error { return VerifyResponse(testKey, PathStop, "100", "100", 200, []byte(`{}`), sig) },
		"ts echo":   func() error { return VerifyResponse(testKey, PathStop, "100", "101", 200, body, sig) },
		"ts signed": func() error { return VerifyResponse(testKey, PathStop, "101", "101", 200, body, sig) },
	} {
		if err := fn(); err == nil {
			t.Errorf("%s: mismatch accepted", name)
		}
	}
}

func TestRequestSignatureFormat(t *testing.T) {
	// 钉住 ADR 签名串：HMAC(key, "req\nMETHOD\nPATH\nts\nsha256(body)")。
	body := []byte("x")
	want := mac(testKey, "req", "POST", "/collect", "42", BodyHash(body))
	if got := SignRequest(testKey, "POST", "/collect", "42", body); got != want {
		t.Fatalf("SignRequest = %s, want %s", got, want)
	}
}

// 未知版本即使签名有效也必须被明确拒绝，处理函数不得运行。
func TestUnknownVersionRejected(t *testing.T) {
	for _, v := range []string{"2", "0", "", "abc", "1.0", "01x"} {
		t.Run("v="+v, func(t *testing.T) {
			f, c := newFake(t, nil)
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			req, _ := http.NewRequest(http.MethodPost, c.BaseURL+PathStop, nil)
			if v != "" {
				req.Header.Set(HeaderVersion, v)
			}
			req.Header.Set(HeaderTimestamp, ts)
			req.Header.Set(HeaderSignature, SignRequest(testKey, "POST", PathStop, ts, nil))
			resp, err := c.HTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 400 {
				t.Fatalf("status = %d, body=%s", resp.StatusCode, data)
			}
			if err := VerifyResponse(testKey, PathStop, ts, resp.Header.Get(HeaderTimestamp), resp.StatusCode, data, resp.Header.Get(HeaderSignature)); err != nil {
				t.Fatalf("rejection not signed: %v", err)
			}
			if !bytes.Contains(data, []byte(CodeUnsupportedVersion)) {
				t.Fatalf("body = %s", data)
			}
			if len(f.Calls()) != 0 {
				t.Fatalf("handler ran for unknown version: %v", f.Calls())
			}
		})
	}
}

func TestBundleMismatchCarriesDiagnostics(t *testing.T) {
	bundle := []byte("real-bundle-bytes")
	_, c := newFake(t, func(f *Fake) {
		f.OnBundle = func() Result { return Result{Status: 200, Body: bundle} }
	})
	want := CollectResponse{BundleSHA256: BodyHash([]byte("other")), BundleBytes: 5}
	data, err := c.Bundle(context.Background(), want)
	var mm *BundleMismatchError
	if !errors.As(err, &mm) || data != nil {
		t.Fatalf("Bundle = %v, %v; want BundleMismatchError and no data", data, err)
	}
	if mm.ExpectedSHA256 != want.BundleSHA256 || mm.ActualSHA256 != BodyHash(bundle) || mm.ActualBytes != int64(len(bundle)) {
		t.Fatalf("diagnostics incomplete: %+v", mm)
	}

	ok := CollectResponse{BundleSHA256: BodyHash(bundle), BundleBytes: int64(len(bundle))}
	got, err := c.Bundle(context.Background(), ok)
	if err != nil || !bytes.Equal(got, bundle) {
		t.Fatalf("Bundle ok = %q, %v", got, err)
	}
}

func TestStatusErrorsAreDistinguishable(t *testing.T) {
	_, c := newFake(t, func(f *Fake) {
		f.OnCollect = func() Result {
			return ErrResult(409, CodeProcessesAlive, "alive", map[string]any{"pids": []int{7}})
		}
	})
	_, err := c.Collect(context.Background())
	if !IsStatus(err, 409, CodeProcessesAlive) || IsStatus(err, 422, "") {
		t.Fatalf("err = %v", err)
	}
}

// 控制类响应（stop 等）有 1 MiB 上限；bundle 走自己的上限。
func TestResponseLimitsPerOperation(t *testing.T) {
	big := bytes.Repeat([]byte("x"), MaxControlResponseBytes+1)
	_, c := newFake(t, func(f *Fake) {
		f.OnStop = func() Result { return Result{Status: 200, Body: big} }
		f.OnBundle = func() Result { return Result{Status: 200, Body: big} }
	})
	if _, err := c.Stop(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized control response accepted: %v", err)
	}
	want := CollectResponse{BundleSHA256: BodyHash(big), BundleBytes: int64(len(big))}
	if _, err := c.Bundle(context.Background(), want); err != nil {
		t.Fatalf("bundle within its own limit rejected: %v", err)
	}
	c.MaxBundleBytes = int64(len(big)) - 1
	if _, err := c.Bundle(context.Background(), want); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("bundle over MaxBundleBytes accepted: %v", err)
	}
}

func TestClientRejectsUnknownResponseVersion(t *testing.T) {
	_, c := newFake(t, nil)
	withMutator(c, &mutator{resp: func(r *http.Response) { r.Header.Set(HeaderVersion, "2") }})
	if _, err := c.Stop(t.Context()); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("unknown response version accepted: %v", err)
	}
}
