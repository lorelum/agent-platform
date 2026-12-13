package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	MaxControlResponseBytes = 1 << 20
	// DefaultMaxBundleBytes 默认 bundle 上限，高于 collector 默认总量上限 32 MiB（含 tar/gzip 开销）。
	DefaultMaxBundleBytes = 64 << 20
)

// defaultHTTP 在调用方没给 HTTP 客户端时使用：整体超时有界，不用无超时的 http.DefaultClient。
var defaultHTTP = &http.Client{Timeout: 2 * time.Minute}

// Client 是 CP 侧客户端：对每个请求签名，并在返回前校验响应签名。
// 响应签名无效（篡改、缺失、时间戳不符）一律返回错误，不交出响应体。
type Client struct {
	// BaseURL 形如 http://10.0.0.5:9001，不含端点路径。签名只绑定端点路径
	// （PathStop 等），所以经反向代理加前缀转发时仍可验证。
	BaseURL string
	HTTP    *http.Client
	Key     []byte
	Now     func() time.Time // 默认 time.Now

	// MaxBundleBytes 是 /bundle 响应上限，默认 DefaultMaxBundleBytes；须不小于 collector 的总量上限。
	MaxBundleBytes int64
}

// Response 是已通过签名校验的响应。
type Response struct {
	Status int
	Body   []byte
	Header http.Header
}

// StatusError 表示对端返回了已验签的非 2xx 响应。
type StatusError struct {
	Path   string
	Status int
	Code   string
	Msg    string
	Detail map[string]any
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("protocol: %s: HTTP %d %s: %s", e.Path, e.Status, e.Code, e.Msg)
}

// BundleMismatchError 表示 /bundle 取回的字节与 collect 声明的摘要不一致。携带期望/
// 实际摘要与字节数，用于定位 #234 里未查明的 bundleVerified=false；调用方须丢弃 bundle。
type BundleMismatchError struct {
	ExpectedSHA256, ActualSHA256 string
	ExpectedBytes, ActualBytes   int64
}

func (e *BundleMismatchError) Error() string {
	return fmt.Sprintf("protocol: bundle mismatch: expected sha256=%s bytes=%d, got sha256=%s bytes=%d",
		e.ExpectedSHA256, e.ExpectedBytes, e.ActualSHA256, e.ActualBytes)
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Do 向 path 发送 POST 并验签，响应体上限 MaxControlResponseBytes（stop/collect/done/inputs 的小响应）。
// 非 2xx 响应以 *StatusError 返回（响应本身已验签）。
func (c *Client) Do(ctx context.Context, path string, body []byte) (*Response, error) {
	return c.do(ctx, path, body, MaxControlResponseBytes)
}

func (c *Client) do(ctx context.Context, path string, body []byte, limit int64) (*Response, error) {
	ts := strconv.FormatInt(c.now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("protocol: build request: %w", err)
	}
	req.Header.Set(HeaderVersion, strconv.Itoa(ProtocolVersion))
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, SignRequest(c.Key, http.MethodPost, path, ts, body))
	req.Header.Set("Content-Type", "application/octet-stream")

	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("protocol: %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("protocol: %s: read response: %w", path, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("protocol: %s: response exceeds %d bytes", path, limit)
	}
	if err := CheckVersion(resp.Header.Get(HeaderVersion)); err != nil {
		return nil, fmt.Errorf("protocol: %s: %w", path, err)
	}
	if err := VerifyResponse(c.Key, path, ts, resp.Header.Get(HeaderTimestamp), resp.StatusCode, data, resp.Header.Get(HeaderSignature)); err != nil {
		return nil, fmt.Errorf("protocol: %s: HTTP %d: %w", path, resp.StatusCode, err)
	}
	out := &Response{Status: resp.StatusCode, Body: data, Header: resp.Header}
	if resp.StatusCode/100 != 2 {
		se := &StatusError{Path: path, Status: resp.StatusCode}
		var eb ErrorBody
		if json.Unmarshal(data, &eb) == nil {
			se.Code, se.Msg, se.Detail = eb.Code, eb.Message, eb.Detail
		} else {
			se.Msg = string(data)
		}
		return out, se
	}
	return out, nil
}

func (c *Client) call(ctx context.Context, path string, body []byte, out any) error {
	resp, err := c.Do(ctx, path, body)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("protocol: %s: decode response: %w", path, err)
	}
	return nil
}

// Inputs 向 inputs 容器推送 tar.gz 输入包。
func (c *Client) Inputs(ctx context.Context, tgz []byte) (InputsResponse, error) {
	var out InputsResponse
	err := c.call(ctx, PathInputs, tgz, &out)
	return out, err
}

// Stop 让 collector 对任务 UID 全部进程发 SIGKILL。
func (c *Client) Stop(ctx context.Context) (StopResponse, error) {
	var out StopResponse
	err := c.call(ctx, PathStop, nil, &out)
	return out, err
}

// Collect 触发收集。409（进程仍存活）与 422（拒绝类）以 *StatusError 返回，
// 用 Code 区分。
func (c *Client) Collect(ctx context.Context) (CollectResponse, error) {
	var out CollectResponse
	err := c.call(ctx, PathCollect, nil, &out)
	return out, err
}

// Bundle 取回 bundle 并按 collect 响应里的摘要与字节数校验；不一致返回
// *BundleMismatchError 且不返回数据。
func (c *Client) Bundle(ctx context.Context, want CollectResponse) ([]byte, error) {
	limit := c.MaxBundleBytes
	if limit <= 0 {
		limit = DefaultMaxBundleBytes
	}
	resp, err := c.do(ctx, PathBundle, nil, limit)
	if err != nil {
		return nil, err
	}
	got := BodyHash(resp.Body)
	if got != want.BundleSHA256 || int64(len(resp.Body)) != want.BundleBytes {
		return nil, &BundleMismatchError{
			ExpectedSHA256: want.BundleSHA256, ActualSHA256: got,
			ExpectedBytes: want.BundleBytes, ActualBytes: int64(len(resp.Body)),
		}
	}
	return resp.Body, nil
}

// Done 通知 collector 退出。
func (c *Client) Done(ctx context.Context) error {
	return c.call(ctx, PathDone, nil, nil)
}

// IsStatus 判断 err 是否为指定 HTTP 状态与（可选）错误码的 *StatusError。
func IsStatus(err error, status int, code string) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == status && (code == "" || se.Code == code)
}
