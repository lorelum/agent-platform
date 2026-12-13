package pod

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

const shutdownGrace = 5 * time.Second

// serveUntil 在 ln 上提供 s，直到 done 关闭（正常结束，返回 nil）或 ctx 取消。
// 退出前用 Shutdown 等在途响应写完，保证触发退出的那个响应已送达 CP。
func serveUntil(ctx context.Context, s *protocol.Server, ln net.Listener, done <-chan struct{}) error {
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	var result error
	select {
	case <-done:
	case <-ctx.Done():
		result = ctx.Err()
	case err := <-errCh:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && result == nil {
		result = err
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) && result == nil {
		result = err
	}
	return result
}
