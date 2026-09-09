package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// idleWatchRT 在 Transport 外再包一层：response body 空闲看门狗（ADR 0003）。
// 标准库没有 response-body idle timeout 旋钮，自实现：每次成功 Read 重置计时器，
// 超时则取消请求 context——Transport 会安全中断阻塞中的 body 读（连接随即回收）。
// 这不是总时长上限：只要持续有字节（SSE keepalive/正常 token 流）就永不触发。
type idleWatchRT struct {
	base http.RoundTripper
	idle time.Duration // <=0 禁用
}

func (rt *idleWatchRT) RoundTrip(req *http.Request) (*http.Response, error) {
	// 对齐 nginx 基线：不向上游发送 X-Forwarded-*（ReverseProxy 会自动追加
	// X-Forwarded-For，在 Director 里 Del 会被追加逻辑覆盖，必须在传输层摘除）。
	req.Header.Del("X-Forwarded-For")
	req.Header.Del("X-Forwarded-Host")
	req.Header.Del("X-Forwarded-Proto")

	if rt.idle <= 0 {
		return rt.base.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := rt.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = newIdleBody(resp.Body, cancel, rt.idle)
	return resp, nil
}

type idleBody struct {
	rc       io.ReadCloser
	cancel   context.CancelFunc
	idle     time.Duration
	timer    *time.Timer
	mu       sync.Mutex
	closed   bool
	timedOut atomic.Bool
}

func newIdleBody(rc io.ReadCloser, cancel context.CancelFunc, idle time.Duration) *idleBody {
	b := &idleBody{rc: rc, cancel: cancel, idle: idle}
	b.timer = time.AfterFunc(idle, func() {
		b.timedOut.Store(true)
		cancel() // Transport 中断阻塞中的 body 读；连接由 Transport 回收
	})
	return b
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.mu.Lock()
		if !b.closed {
			b.timer.Reset(b.idle)
		}
		b.mu.Unlock()
	}
	if err != nil && b.timedOut.Load() {
		return n, fmt.Errorf("response body 空闲超过 %v（idle watchdog 截断）: %w", b.idle, err)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.timer.Stop()
	b.mu.Unlock()
	b.cancel()
	return b.rc.Close()
}

func jsonEncode(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	return enc.Encode(v)
}
