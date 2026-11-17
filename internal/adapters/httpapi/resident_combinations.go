package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"net/http"
)

func (s *Server) handleGetResidentCandidate(w http.ResponseWriter, r *http.Request) {
	candidate, err := s.combinations.GetResidentCandidate(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, candidate)
}

func (s *Server) handleSetResidentCandidate(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "resident orchestration unavailable")
		return
	}
	var request struct {
		BaseTag  string `json:"baseTag"`
		CodexTag string `json:"codexTag"`
		OMPTag   string `json:"ompTag"`
	}
	if err := decodeLimitedJSON(w, r, &request, maxJSONBodyBytes); err != nil || request.BaseTag == "" || request.CodexTag == "" || request.OMPTag == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "base, codex and omp baseline tags are required")
		return
	}
	candidate, err := s.creator.RegisterResidentCandidate(r.Context(), request.BaseTag, request.CodexTag, request.OMPTag)
	if err != nil {
		writeResidentOperationError(w, err)
		return
	}
	s.recordAudit(r.Context(), "resident_candidate.register", "resident_candidate", candidate)
	writeJSON(w, http.StatusOK, candidate)
}

type residentUpdateRequest struct {
	Revision    *int64                           `json:"revision"`
	Maintenance *bool                            `json:"maintenance"`
	OMPConfigID string                           `json:"ompConfigId,omitempty"`
	Target      *environment.ResidentCombination `json:"target"`
}

func (s *Server) handleUpdateResident(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "resident operations unavailable")
		return
	}
	var req residentUpdateRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid resident update")
		return
	}
	if req.Revision == nil || req.Maintenance == nil || req.Target == nil || r.Header.Get("Idempotency-Key") == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "revision, maintenance, target and Idempotency-Key are required")
		return
	}
	container, _, err := s.creator.UpdateCombination(r.Context(), r.PathValue("containerID"), r.Header.Get("Idempotency-Key"), *req.Revision, *req.Maintenance, req.OMPConfigID, *req.Target)
	if err != nil {
		writeResidentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ContainerDetailView{ContainerView: s.containerViewOf(container), Version: container.DesiredRevision})
}

func (s *Server) handleCollectResidentFacts(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "resident operations unavailable")
		return
	}
	var req struct {
		External *environment.ResourceFacts `json:"external,omitempty"`
	}
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid resident facts")
		return
	}
	refs, err := s.lifecycle.CollectFacts(r.Context(), r.PathValue("containerID"), req.External)
	if err != nil {
		writeResidentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, refs)
}

func (s *Server) handleCheckResidentUpdate(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, 503, "RELEASE_CHECK_FAILED", "检查更新不可用")
		return
	}
	result, err := s.creator.CheckResidentUpdate(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeResidentOperationError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) handleResidentUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if s.lifecycle == nil {
		writeAPIError(w, 503, "RUNTIME_OBSERVATION_UNAVAILABLE", "运行观测不可用")
		return
	}
	id := r.PathValue("containerID")
	var snap workerops.Snapshot
	if s.runtimeSnap != nil {
		snap, _ = s.runtimeSnap(id)
	}
	result, err := s.lifecycle.ObserveResident(r.Context(), id, snap.PodUID, snap.State == workerops.StateHealthy)
	if err != nil {
		if errors.Is(err, environment.ErrConflict) || errors.Is(err, apperr.ErrConflict) {
			writeAPIError(w, 409, "CONFLICT", "实例或资源归属已变化，请刷新后核对维护状态")
		} else {
			writeAPIError(w, 503, "RUNTIME_OBSERVATION_UNAVAILABLE", "无法核验实际运行资源；不代表更新成功或失败")
		}
		return
	}
	writeJSON(w, 200, result)
}

func writeResidentOperationError(w http.ResponseWriter, err error) {
	if errors.Is(err, controlplane.ErrReleaseUnavailable) {
		writeAPIError(w, 503, "RELEASE_CHECK_FAILED", "无法核验发布：请核对专用凭据、发布证据保留期和网络；未使用人工候选或旧发布兜底")
		return
	}
	if errors.Is(err, environment.ErrIncomplete) || errors.Is(err, environment.ErrSpecDrift) || errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrConflict) || errors.Is(err, apperr.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "CONFLICT", err.Error())
		return
	}
	if errors.Is(err, environment.ErrInvalidSpec) || errors.Is(err, apperr.ErrInvalid) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	writeMappedAPIError(w, err)
}
