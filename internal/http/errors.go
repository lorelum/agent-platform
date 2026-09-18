package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/lorelum/agent-platform/internal/gatewayclient"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/storage"
)

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
	TraceID string `json:"traceId"`
}

type apiErrorResponse struct {
	Error apiErrorBody `json:"error"`
}

var traceSequence atomic.Uint64

func newTraceID() string {
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), traceSequence.Add(1))
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	traceID := newTraceID()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Trace-ID", traceID)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiErrorResponse{Error: apiErrorBody{
		Code: code, Message: message, Status: status, TraceID: traceID,
	}})
}

func writeMappedAPIError(w http.ResponseWriter, err error) {
	status, code, message := classifyAPIError(err)
	writeAPIError(w, status, code, message)
}

func classifyAPIError(err error) (status int, code, message string) {
	if errors.Is(err, lifecycle.ErrOperatorUnavailable) {
		return http.StatusServiceUnavailable, "INTERNAL", "Kubernetes integration is unavailable"
	}
	if errors.Is(err, lifecycle.ErrUnsupportedFramework) {
		return http.StatusUnprocessableEntity, "MODEL_UNAVAILABLE", "framework is unavailable"
	}
	if errors.Is(err, storage.ErrLimit) {
		return http.StatusConflict, "CONFLICT", "container limit reached"
	}
	if errors.Is(err, lifecycle.ErrRuntimeUnavailable) {
		return http.StatusServiceUnavailable, "INTERNAL", "runtime integration is unavailable"
	}
	// 会话入口的容器状态拒绝（#117）：failed/deleting 不接受 session start。
	if errors.Is(err, errInvalidContainerState) {
		return http.StatusConflict, "INVALID_STATE", "container state rejects session start"
	}
	// 上游名单拉取（#111）：调用方能区分凭据错误 / 端点不支持 / 超时。
	if errors.Is(err, k8s.ErrUpstreamAliasNotFound) {
		return http.StatusNotFound, "UPSTREAM_ALIAS_NOT_FOUND", "preset upstream alias is not configured"
	}
	if errors.Is(err, k8s.ErrUpstreamConfigMissing) {
		return http.StatusServiceUnavailable, "UPSTREAM_NOT_CONFIGURED", "gateway upstream credentials are not configured"
	}
	if errors.Is(err, k8s.ErrUpstreamAuth) {
		return http.StatusBadGateway, "UPSTREAM_AUTH_FAILED", "upstream rejected the configured credentials"
	}
	if errors.Is(err, k8s.ErrUpstreamUnsupported) {
		return http.StatusBadGateway, "UPSTREAM_ENDPOINT_UNSUPPORTED", "upstream does not expose /v1/models"
	}
	if errors.Is(err, k8s.ErrUpstreamTimeout) {
		return http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "upstream models request timed out"
	}
	if errors.Is(err, k8s.ErrUpstreamUnreachable) {
		return http.StatusBadGateway, "UPSTREAM_UNREACHABLE", "upstream models request failed"
	}
	var gatewayErr *gatewayclient.Error
	if errors.As(err, &gatewayErr) {
		if gatewayErr.Status == http.StatusServiceUnavailable && errors.Is(gatewayErr.Err, gatewayclient.ErrNotConfigured) {
			return http.StatusServiceUnavailable, "INTERNAL", "gateway integration is not configured"
		}
		if gatewayErr.Status == http.StatusBadRequest {
			return http.StatusBadRequest, "INVALID_ARGUMENT", "invalid gateway request"
		}
		// 网关 404 = 请求的目标不存在（当前只有「预置上游组未定义」一种，ADR 0010）：
		// 保持 404 语义，不降级成 502——调用方要能区分「配置里没有这个别名」与「网关坏了」。
		if gatewayErr.Status == http.StatusNotFound {
			return http.StatusNotFound, "UPSTREAM_ALIAS_NOT_FOUND", "preset upstream alias is not configured"
		}
		// 网关 409 = 组操作的取值/名字冲突（#156：整对值重复、改名目标已存在）：
		// 保持冲突语义，不降级成 502——调用方要能区分「换个名字/换组取值」与「网关坏了」。
		// 网关报文里点名了冲突组（「取值与预置组 "x" 完全相同」），这里原样带上：只给通用
		// 文案的话界面上看不出跟哪一组撞了（#156 live 验收反馈）。
		if gatewayErr.Status == http.StatusConflict {
			message := "gateway reports a conflicting preset upstream group"
			if gatewayErr.Detail != "" {
				message = message + ": " + gatewayErr.Detail
			}
			return http.StatusConflict, "CONFLICT", message
		}
		if gatewayErr.Status == http.StatusGatewayTimeout {
			return http.StatusGatewayTimeout, "INTERNAL", "gateway request timed out"
		}
		if gatewayErr.Status == http.StatusServiceUnavailable {
			return http.StatusServiceUnavailable, "INTERNAL", "gateway unavailable"
		}
		return http.StatusBadGateway, "INTERNAL", "gateway request failed"
	}
	if errors.Is(err, storage.ErrNotFound) {
		return http.StatusNotFound, "NOT_FOUND", "resource not found"
	}
	if errors.Is(err, storage.ErrConflict) {
		return http.StatusConflict, "CONFLICT", "resource conflict"
	}
	if errors.Is(err, storage.ErrInvalid) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid"
	}
	return http.StatusInternalServerError, "INTERNAL", "internal server error"
}
