package http

// 容器生命周期路由（#117）：释放（Scale 0）/ 真删除（confirm 二次确认）。
// 旧 DELETE「删对象保 PVC」语义已废弃——release 与 purge 拆分为两个动作。

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/storage"
)

// handleRelease 释放（Scale 0，停算力保对象）：幂等——已 released 仍 202。
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.creator == nil {
		container, err := s.store.GetContainer(r.Context(), id)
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
	if err := s.creator.Release(r.Context(), id); err != nil {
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
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container purge unavailable")
		return
	}
	if err := s.creator.Purge(r.Context(), id); err != nil {
		// Purge 的 ErrConflict 唯一来源是非 released 状态拒绝（purge 语义：
		// 先释放再真删）——按契约映射 INVALID_STATE 而非泛化 CONFLICT。
		if errors.Is(err, storage.ErrConflict) {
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
// INVALID_STATE（对齐 purge 的守卫映射风格；released 的恢复入口是 session
// start 唤醒，语义不合并）。
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container restart unavailable")
		return
	}
	if err := s.creator.Restart(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "INVALID_STATE",
				"restart requires running status; released containers wake via session start")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "running"})
}

// errInvalidContainerState 会话入口的容器状态拒绝（409 映射）。
var errInvalidContainerState = errors.New("container state rejects session start")

// wakeContainerIfReleased 唤醒钩子（#117）：session start 打到 released 容器时
// 同步触发唤醒（等待为链路各段上限之和：对象供给 120s + 就绪等待 300s +
// 注册 60s，最坏串行 ~8min，失败由 reconcile 兜底；唤醒即开新会话——历史
// 接续属 thread/resume 非目标）。creating/running 放行；failed/deleting
// 显式拒绝。返回错误时已保证语义完整（含 wake 失败原因），由调用方统一映射。
func (s *Server) wakeContainerIfReleased(ctx context.Context, id string) error {
	if s.store == nil {
		return nil
	}
	container, err := s.store.GetContainer(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil // 容器不存在交由后续 Start/EnsureContainer 路径按既有语义处理
		}
		return fmt.Errorf("load container for wake check: %w", err)
	}
	switch container.Status {
	case "running", "creating":
		return nil // creating：供给在途，会话调用按既有语义排队/失败
	case "released":
		if s.creator == nil {
			return errInvalidContainerState
		}
		if err := s.creator.Wake(ctx, id); err != nil {
			return fmt.Errorf("wake released container: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("%w: status %q（failed 由重试循环恢复，deleting 已不可用）", errInvalidContainerState, container.Status)
	}
}

// SetActivityProvider 装配活动快照提供方（tcp 部署态 = main 适配器；nil =
// stdio/未装配，详情 API 省略字段）。
func (s *Server) SetActivityProvider(f func(ctx context.Context, containerID string) (lifecycle.ActivitySnapshot, error)) {
	s.activity = f
}
