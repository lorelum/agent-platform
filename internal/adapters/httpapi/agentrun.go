package httpapi

import (
	"errors"
	"net/http"

	"github.com/lorelum/agent-platform/internal/agentrun"
)

func (s *Server) SetAgentRuns(service *agentrun.Service) { s.agentRuns = service }

func (s *Server) agentRunRoutes() {
	s.mux.Handle("/v1/agent-definitions/{definitionId}/versions", s.requireUser(methodHandler(http.MethodPost, s.publishAgentDefinition)))
	s.mux.Handle("/v1/agent-runs", s.requireUser(methodHandler(http.MethodPost, s.submitAgentRun)))
	s.mux.Handle("/v1/agent-runs/{runId}", s.requireUser(methodHandler(http.MethodGet, s.getAgentRun)))
}

func (s *Server) publishAgentDefinition(w http.ResponseWriter, r *http.Request) {
	var input agentrun.Definition
	if err := decodeJSON(w, r, &input); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid Agent definition JSON")
		return
	}
	version, err := s.agentRuns.Publish(r.Context(), currentAccount(r).ID, r.PathValue("definitionId"), input)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, version)
}

func (s *Server) submitAgentRun(w http.ResponseWriter, r *http.Request) {
	var input agentrun.Submission
	if err := decodeJSON(w, r, &input); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid Agent Run JSON")
		return
	}
	receipt, err := s.agentRuns.Submit(r.Context(), currentAccount(r).ID, input)
	if err != nil {
		if errors.Is(err, agentrun.ErrUnavailable) {
			writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "Agent Run dispatch unavailable")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/agent-runs/"+receipt.RunID)
	writeJSON(w, http.StatusAccepted, receipt)
}

func (s *Server) getAgentRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	run, err := s.agentRuns.Get(r.Context(), currentAccount(r).ID, r.PathValue("runId"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}
