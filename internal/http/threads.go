// threads 端点（#114）：容器全部 codex 会话列表（rollout 全量，覆盖手机
// 通道等所有入口）——实时透传只读，不落库、不动既有编排面 session API。
package http

import (
	"net/http"
	"strconv"
)

// handleListThreads GET /v1/containers/{containerId}/threads?limit=&cursor=
// （limit/cursor 为 codex thread/list 原生分页参数透传）。
func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request) {
	if s.sessMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "session manager unavailable")
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "limit must be an integer in [1,100]")
			return
		}
		limit = n
	}
	cursor := r.URL.Query().Get("cursor")
	result, err := s.sessMgr.ListThreads(r.Context(), r.PathValue("containerID"), limit, cursor)
	if err != nil {
		if s.logger != nil {
			s.logger.Error("list threads", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
