package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const (
	execAuthPrefix = "/admin/executions/"
	execAuthSuffix = "/authorization"
)

// executionAuthPath 匹配 /admin/executions/{id}/authorization（id 恰一段，形状由 handler 校验）。
func executionAuthPath(path string) bool {
	rest, ok := strings.CutPrefix(path, execAuthPrefix)
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, execAuthSuffix)
	return ok && id != "" && !strings.Contains(id, "/")
}

// ExecRegistrationView 是登记/撤销响应体（响应头同样带实例 ID）。
type ExecRegistrationView struct {
	ExecutionID string `json:"executionId"`
	InstanceID  string `json:"instanceId"`
	Revoked     bool   `json:"revoked,omitempty"`
}

func (a *AdminPlane) handleExecutionAuthorization(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, execAuthPrefix), execAuthSuffix)
	switch r.Method {
	case http.MethodPut:
		a.handlePutExecutionAuthorization(w, r, id)
	case http.MethodDelete:
		if !execIDPattern.MatchString(id) {
			writeError(w, http.StatusBadRequest, "invalid_authorization", "execution id 形状非法")
			return
		}
		a.opts.Exec.Revoke(id)
		writeJSON(w, http.StatusOK, ExecRegistrationView{ExecutionID: id, InstanceID: a.opts.Exec.InstanceID(), Revoked: true})
	default:
		writeError(w, http.StatusNotFound, "not_found", "白名单外路径/方法")
	}
}

func (a *AdminPlane) handlePutExecutionAuthorization(w http.ResponseWriter, r *http.Request, id string) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.opts.MaxUpdateBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "请求体超过上限")
		return
	}
	var in ExecAuthorization
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_authorization", "登记体不是合法的授权 JSON")
		return
	}
	switch err := a.opts.Exec.Register(id, in); {
	case err == nil:
		writeJSON(w, http.StatusOK, ExecRegistrationView{ExecutionID: id, InstanceID: a.opts.Exec.InstanceID()})
	case errors.Is(err, ErrExecInvalid):
		writeError(w, http.StatusBadRequest, "invalid_authorization", err.Error())
	case errors.Is(err, ErrExecConflict):
		writeError(w, http.StatusConflict, "authorization_conflict", "登记冲突：内容不同、令牌已被占用或授权已撤销")
	case errors.Is(err, ErrExecRegistryFull):
		writeError(w, http.StatusServiceUnavailable, "registry_full", "授权登记已达上限")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "登记失败")
	}
}
