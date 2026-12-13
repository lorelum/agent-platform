package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"net/http"
)

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.lifecycle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container release unavailable")
		return
	}
	if err := s.lifecycle.Release(r.Context(), id); err != nil {
		if errors.Is(err, environment.ErrInvalidState) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"释放环境失败：仅运行中或失败的环境允许释放，请刷新状态后选择操作。")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "released"})
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		writeAPIError(w, http.StatusBadRequest, "CONFIRM_REQUIRED",
			"permanent delete requires ?confirm=<containerId>; to stop compute only (keep objects), use POST /v1/containers/"+id+"/release")
		return
	}
	if confirm != id {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "confirm must equal the container id")
		return
	}
	if s.lifecycle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container purge unavailable")
		return
	}
	if err := s.lifecycle.Purge(r.Context(), id); err != nil {
		if errors.Is(err, environment.ErrInvalidState) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"永久删除环境失败：仅已释放的环境允许删除，请先释放环境，确认已释放后再删除。")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "deleting"})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.lifecycle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container restart unavailable")
		return
	}
	if err := s.lifecycle.Restart(r.Context(), id); err != nil {
		if errors.Is(err, environment.ErrInvalidState) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"重启环境失败：仅运行中的环境允许重启；已释放的环境请使用唤醒，其他状态请刷新后选择操作。")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "running"})
}

// handleWake 只受理容器准备请求，不创建或接续原生会话，也不等待 Ready/IPC 注册。
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	if s.lifecycle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container wake unavailable")
		return
	}
	container, err := s.lifecycle.RequestWake(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	code := http.StatusAccepted
	if container.Status == "running" {
		// 已 running 仅回读当前状态；不是新的健康探测或原生端口保证。
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{"containerId": container.ID, "status": container.Status})
}
