package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	"net/http"
)

const residentImageRepoPrefix = "ghcr.io/lorelum/agent-platform/"

type residentAgentCapabilitiesView struct {
	Instructions bool `json:"instructions"`
	MCP          bool `json:"mcp"`
	Plugins      bool `json:"plugins"`
}

type residentAgentView struct {
	ID           string                        `json:"id"`
	DisplayName  string                        `json:"displayName"`
	Capabilities residentAgentCapabilitiesView `json:"capabilities"`
}

func (s *Server) handleListResidentAgents(w http.ResponseWriter, r *http.Request) {
	agents := residentagents.Default().Agents()
	items := make([]residentAgentView, 0, len(agents))
	for _, agent := range agents {
		items = append(items, residentAgentView{
			ID:          agent.ID,
			DisplayName: agent.DisplayName,
			Capabilities: residentAgentCapabilitiesView{
				Instructions: agent.AssemblyCapabilities.Instructions,
				MCP:          agent.AssemblyCapabilities.MCP,
				Plugins:      agent.AssemblyCapabilities.Plugins,
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func validResidentCandidate(manifest residentagents.Manifest, candidate environment.ResidentCombination) bool {
	agents := manifest.Agents()
	if len(candidate.Agents) != len(agents) || candidate.Base.Tag == "" ||
		candidate.Base.Repository != residentImageRepoPrefix+"resident-worker" {
		return false
	}
	for _, agent := range agents {
		img, ok := candidate.Agents[agent.ID]
		if !ok || img.Repository != residentImageRepoPrefix+agent.ImageName || img.Tag != candidate.Base.Tag {
			return false
		}
	}
	return true
}

func (s *Server) handleGetResidentCandidate(w http.ResponseWriter, r *http.Request) {
	candidate, err := s.combinations.GetResidentCandidate(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, candidate)
}

// Keep accepting baseline-v2.58 inputs without making the retired field part
// of the combination, its response, or any newly persisted state.
type residentCombinationInput struct {
	environment.ResidentCombination
	RetiredOMPVersion string `json:"customOmpVersion"`
}

func (s *Server) handleSetResidentCandidate(w http.ResponseWriter, r *http.Request) {
	var candidate residentCombinationInput
	if err := decodeLimitedJSON(w, r, &candidate, maxJSONBodyBytes); err != nil ||
		!validResidentCandidate(residentagents.Default(), candidate.ResidentCombination) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "complete AgentPlatform candidate with matching base and required resident agent tags required")
		return
	}
	if err := s.combinations.SetResidentCandidate(r.Context(), candidate.ResidentCombination); err != nil {
		writeResidentOperationError(w, err)
		return
	}
	s.recordAudit(r.Context(), "resident_candidate.register", "resident_candidate", candidate.ResidentCombination)
	writeJSON(w, http.StatusOK, candidate.ResidentCombination)
}

type residentUpdateRequest struct {
	Mode     *string                   `json:"mode"`
	Revision *int64                    `json:"revision"`
	Target   *residentCombinationInput `json:"target"`
}

func (s *Server) handleUpdateResident(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "resident operations unavailable")
		return
	}
	mode := usecase.RejectIfBusy
	req := residentUpdateRequest{Mode: &mode}
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid resident update")
		return
	}
	if req.Revision == nil || req.Target == nil || r.Header.Get("Idempotency-Key") == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "revision, target and Idempotency-Key are required")
		return
	}
	if req.Mode == nil || *req.Mode == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid update mode")
		return
	}
	container, _, err := s.creator.UpdateCombination(r.Context(), r.PathValue("containerID"), usecase.ResidentUpdate{
		Key: r.Header.Get("Idempotency-Key"), Revision: *req.Revision, Target: req.Target.ResidentCombination, Mode: *req.Mode,
	})
	if err != nil {
		writeResidentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ContainerDetailView{ContainerView: s.containerViewOf(container), Version: container.DesiredRevision})
}

func (s *Server) handleCheckResidentUpdate(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, 503, "INTERNAL", "检查更新不可用")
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
