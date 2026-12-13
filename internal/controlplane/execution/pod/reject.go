package pod

import (
	"fmt"
	"net/http"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

// RejectError 是整体拒绝（无截断、无部分结果）：携带 HTTP 状态与可区分的错误码。
type RejectError struct {
	Status int
	Code   string
	Msg    string
	Path   string // 相关条目（相对路径），可空
}

func (e *RejectError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s: %s: %s", e.Code, e.Path, e.Msg)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Msg)
}

func reject422(code, path, format string, args ...any) *RejectError {
	return &RejectError{Status: http.StatusUnprocessableEntity, Code: code, Path: path, Msg: fmt.Sprintf(format, args...)}
}

func (e *RejectError) result() protocol.Result {
	var detail map[string]any
	if e.Path != "" {
		detail = map[string]any{"path": e.Path}
	}
	return protocol.ErrResult(e.Status, e.Code, e.Msg, detail)
}
