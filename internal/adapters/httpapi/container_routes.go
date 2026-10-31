package httpapi

// 容器生命周期路由（#117）：释放（Scale 0）/ 真删除（confirm 二次确认）。
// 旧 DELETE「删对象保 PVC」语义已废弃——release 与 purge 拆分为两个动作。

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/apperr"
	"net/http"
)

// handleRelease 释放（Scale 0，停算力保对象）：幂等——已 released 仍 202。
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.lifecycle == nil {
		container, err := s.containers.GetContainer(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		if container.Status == "released" {
			writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "released"})
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container release unavailable")
		return
	}
	if err := s.lifecycle.Release(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "released"})
}

// handlePurge 真删除（删对象 + PVC×3 + owned Secret；ADR 0013 起容器行随
// purge 删除，deleting 为瞬态，后续 GET 404）。二次确认：
// query 参数 confirm 必须等于 containerId（否则 400 并指引 /release——旧
// DELETE 语义的 breaking 变更，#117 契约对齐）；非 released 状态 409 指引先释放。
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
		// Purge 的 ErrConflict 唯一来源是非 released 状态拒绝（purge 语义：
		// 先释放再真删）——按契约映射 INVALID_STATE 而非泛化 CONFLICT。
		if errors.Is(err, apperr.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"purge requires released status; release first via POST /v1/containers/"+id+"/release")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "deleting"})
}

// handleRestart 重启 running 容器（滚动重建，状态不变）。非 running 409
// INVALID_STATE（对齐 purge 的守卫映射风格；released 的恢复入口是 /wake，语义不合并）。
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.lifecycle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container restart unavailable")
		return
	}
	if err := s.lifecycle.Restart(r.Context(), id); err != nil {
		if errors.Is(err, apperr.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"restart requires running status; released containers wake via POST /v1/containers/"+id+"/wake")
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
