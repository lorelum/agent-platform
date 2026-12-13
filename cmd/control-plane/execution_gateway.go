package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
)

// 启动期实例读取的总预算覆盖 CP 与网关同时 rollout 的窗口；单次 HTTP 超时（gatewayclient 默认 15s）
// 计入同一预算，不另起计时。耗尽即 fail-closed，不提供执行 API。
const (
	executionGatewayBudget   = 30 * time.Second
	executionGatewayInterval = time.Second
)

// waitExecutionGatewayInstance 在总预算内读取实例 ID。暂时错误按间隔重试，其它错误立即返回。
// 总 ctx 耗尽或被取消时返回 context 错误并附最后一次尝试的错误。
func waitExecutionGatewayInstance(parent context.Context, read func(context.Context) (string, error), budget, interval time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	for {
		instance, err := read(ctx)
		switch {
		case err == nil:
			return instance, nil
		case ctx.Err() != nil:
			return "", fmt.Errorf("%w (last attempt: %w)", ctx.Err(), err)
		case !transientExecutionGatewayErr(err):
			return "", err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("%w (last attempt: %w)", ctx.Err(), err)
		case <-timer.C:
		}
	}
}

// 传输失败（Remote=0，含单次超时的 504）与远端 503 是暂时错误；带 Code 的类型化错误不是。
func transientExecutionGatewayErr(err error) bool {
	var gwErr *gatewayclient.Error
	if !errors.As(err, &gwErr) || gwErr.Code != "" {
		return false
	}
	if gwErr.Remote == 0 {
		return gwErr.Status == http.StatusBadGateway || gwErr.Status == http.StatusGatewayTimeout
	}
	return gwErr.Remote == http.StatusServiceUnavailable
}

// executionGatewayReason 返回安全分类（不含远端报文、URL、凭据或配置）。
// 预算耗尽为 budget_exhausted/<最后一次尝试的原因>。
func executionGatewayReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "budget_exhausted/" + executionGatewayCause(err)
	default:
		return executionGatewayCause(err)
	}
}

func executionGatewayCause(err error) string {
	var gwErr *gatewayclient.Error
	if !errors.As(err, &gwErr) {
		return "unknown"
	}
	switch {
	case gwErr.Code != "":
		return gwErr.Code
	case gwErr.Remote == http.StatusUnauthorized || gwErr.Remote == http.StatusForbidden:
		return "unauthorized"
	case gwErr.Remote == http.StatusServiceUnavailable:
		return "unavailable"
	case gwErr.Remote != 0:
		return "unexpected_status"
	case gwErr.Status == http.StatusGatewayTimeout:
		return "timeout"
	default:
		return "connection_failed"
	}
}
