package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/apperr"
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
	var candidate environment.ResidentCombination
	if err := decodeLimitedJSON(w, r, &candidate, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid complete resident candidate")
		return
	}
	if err := s.combinations.SetResidentCandidate(r.Context(), candidate); err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	s.recordAudit(r.Context(), "resident_candidate.register", "resident_candidate", candidate)
	writeJSON(w, http.StatusOK, candidate)
}

type residentUpdateRequest struct {
	Revision    *int64 `json:"revision"`
	Maintenance *bool  `json:"maintenance"`
	OMPConfigID string `json:"ompConfigId,omitempty"`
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
	if req.Revision == nil || req.Maintenance == nil || r.Header.Get("Idempotency-Key") == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "revision, maintenance and Idempotency-Key are required")
		return
	}
	container, _, err := s.creator.UpdateCombination(r.Context(), r.PathValue("containerID"), r.Header.Get("Idempotency-Key"), *req.Revision, *req.Maintenance, req.OMPConfigID)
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
