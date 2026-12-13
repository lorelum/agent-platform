package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/workerimage"
	"net/http"
	"sync/atomic"
	"time"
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
	if errors.Is(err, accounts.ErrForbidden) {
		return 404, "NOT_FOUND", "resource not found"
	}
	if errors.Is(err, environment.ErrOperatorUnavailable) {
		return http.StatusServiceUnavailable, "INTERNAL", "Kubernetes integration is unavailable"
	}
	if errors.Is(err, environment.ErrUnsupportedFramework) {
		return http.StatusUnprocessableEntity, "MODEL_UNAVAILABLE", "framework is unavailable"
	}
	if errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		return http.StatusUnprocessableEntity, "MODEL_UNAVAILABLE", "framework image is unavailable"
	}
	if errors.Is(err, skills.ErrLimit) {
		var limit *skills.LimitError
		if errors.As(err, &limit) {
			return http.StatusRequestEntityTooLarge, "SKILLS_LIMIT_EXCEEDED", limit.Error()
		}
		return http.StatusRequestEntityTooLarge, "SKILLS_LIMIT_EXCEEDED", "skills content or request exceeds size or file-count limits"
	}
	if errors.Is(err, apperr.ErrLimit) {
		return http.StatusConflict, "CONFLICT", "container limit reached"
	}
	if errors.Is(err, agentconfig.ErrConfigInUse) {
		return http.StatusConflict, "CONFIG_IN_USE", "OMP configuration is referenced by a container"
	}
	if errors.Is(err, agentconfig.ErrSecretsUnavailable) {
		return http.StatusConflict, "CREDENTIALS_UNAVAILABLE", "OMP credential storage is unavailable"
	}
	if errors.Is(err, omp.ErrCredentialsUnavailable) || errors.Is(err, omp.ErrSecretMissing) || errors.Is(err, omp.ErrSecretConflict) {
		return http.StatusConflict, "CREDENTIALS_UNAVAILABLE", "OMP credentials do not match the accepted snapshot"
	}
	if errors.Is(err, omp.ErrPlatformCredential) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "credentials are not allowed in config.yml"
	}
	if errors.Is(err, omp.ErrUnknownSentinel) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "redaction sentinel has no stored value"
	}
	if errors.Is(err, omp.ErrInvalid) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "OMP configuration is invalid"
	}
	if errors.Is(err, environment.ErrRuntimeUnavailable) {
		return http.StatusServiceUnavailable, "INTERNAL", "runtime integration is unavailable"
	}
	// 生命周期拒绝状态与操作锁忙分别映射 INVALID_STATE / CONFLICT。
	if errors.Is(err, environment.ErrInvalidState) {
		return http.StatusConflict, "INVALID_STATE", "container state rejects operation"
	}
	var gatewayErr *gatewayclient.Error
	if errors.As(err, &gatewayErr) {
		switch gatewayErr.Code {
		case "config_write_rejected":
			return 503, "GATEWAY_CONFIG_WRITE_REJECTED", "configuration write was rejected; previous configuration remains active"
		case "config_write_unknown":
			return 504, "GATEWAY_CONFIG_WRITE_UNKNOWN", "configuration may have changed; refresh to verify before any retry"
		case "config_publish_failed":
			return 503, "GATEWAY_CONFIG_PUBLISH_FAILED", "configuration was persisted but could not be safely published; refresh to verify"
		case "config_apply_timeout":
			return 504, "GATEWAY_CONFIG_APPLY_TIMEOUT", "configuration processing did not start before its deadline"
		case "upstream_alias_not_found":
			return 404, "UPSTREAM_ALIAS_NOT_FOUND", "preset upstream alias is not configured"
		case "upstream_not_configured":
			return 503, "UPSTREAM_NOT_CONFIGURED", "gateway upstream credentials are not configured"
		case "upstream_auth_failed":
			return 502, "UPSTREAM_AUTH_FAILED", "upstream rejected the configured credentials"
		case "upstream_endpoint_unsupported":
			return 502, "UPSTREAM_ENDPOINT_UNSUPPORTED", "upstream does not expose /v1/models"
		case "upstream_timeout":
			return 504, "UPSTREAM_TIMEOUT", "upstream models request timed out"
		case "upstream_config_invalid", "upstream_unreachable":
			return 502, "UPSTREAM_UNREACHABLE", "upstream models request failed"
		}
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
	if errors.Is(err, apperr.ErrNotFound) {
		return http.StatusNotFound, "NOT_FOUND", "resource not found"
	}
	if errors.Is(err, apperr.ErrOperationBusy) {
		return http.StatusConflict, "CONFLICT", "worker operation is busy; this request was not accepted; wait for the current operation to finish before retrying"
	}
	if errors.Is(err, apperr.ErrConfirmationExpired) {
		return http.StatusConflict, "CONFLICT", "content, target or version changed; preview again and confirm the updated changes before submitting"
	}
	if errors.Is(err, apperr.ErrNameConflict) {
		return http.StatusConflict, "CONFLICT", "当前范围内已存在同名资源，请更换名称。"
	}
	if errors.Is(err, apperr.ErrReferenced) {
		return http.StatusConflict, "CONFLICT", "资源仍被引用，请先解除引用，再重试。"
	}
	if errors.Is(err, apperr.ErrRevisionConflict) {
		return http.StatusConflict, "CONFLICT", "资源版本已过期，请读取最新版本，核对修改后重新提交。"
	}
	if errors.Is(err, plugins.ErrRuntimeUpdateRequired) {
		return http.StatusConflict, "CONFLICT", "此 Plugin 操作需要先显式更新环境运行组合"
	}
	if errors.Is(err, apperr.ErrConflict) {
		return http.StatusConflict, "CONFLICT", "resource conflict"
	}
	if errors.Is(err, apperr.ErrInvalid) {
		return http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid"
	}
	return http.StatusInternalServerError, "INTERNAL", "internal server error"
}
