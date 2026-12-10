package httpapi

import (
	"errors"
	"mime"
	"net/http"
	"strconv"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
)

func (s *Server) SetAgentRuns(service *agentrun.Service) { s.agentRuns = service }

func (s *Server) agentRunRoutes() {
	s.mux.Handle("/v1/agent-definitions/{definitionId}/versions", s.requireUser(methodHandler(http.MethodPost, s.publishAgentDefinition)))
	s.mux.Handle("/v1/agent-runs", s.requireUser(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet:  s.listAgentRuns,
		http.MethodPost: s.submitAgentRun,
	})))
	s.mux.Handle("/v1/agent-runs/{runId}", s.requireUser(methodHandler(http.MethodGet, s.getAgentRun)))
	s.mux.Handle("/v1/agent-runs/{runId}/artifacts/{artifactId}", s.requireUser(methodHandler(http.MethodGet, s.downloadAgentArtifact)))
	s.customProfileRoutes()
	s.agentTriggerRoutes()
}

func (s *Server) publishAgentDefinition(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Model              string            `json:"model"`
		SystemInstructions string            `json:"systemInstructions"`
		Tools              []string          `json:"tools"`
		ToolPolicies       map[string]string `json:"toolPolicies"`
		Skills             map[string]string `json:"skills"`
		MCPTools           []wire.MCPToolRef `json:"mcpTools"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid Agent definition JSON")
		return
	}
	version, err := s.agentRuns.Publish(r.Context(), currentAccount(r).ID, r.PathValue("definitionId"), agentrun.Definition{
		Model: input.Model, SystemInstructions: input.SystemInstructions, Tools: input.Tools,
		ToolPolicies: input.ToolPolicies, Skills: input.Skills, MCPTools: input.MCPTools,
	})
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
		if errors.Is(err, agentrun.ErrPolicyOverridesUnavailable) {
			writeAPIError(w, http.StatusConflict, agentrun.FailurePolicyOverridesUnavailable, "Worker does not support tool policy overrides")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/agent-runs/"+receipt.RunID)
	writeJSON(w, http.StatusAccepted, receipt)
}

func (s *Server) listAgentRuns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	limit := 25
	if query.Has("limit") {
		var err error
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid Run history limit")
			return
		}
	}
	page, err := s.agentRuns.ListRuns(r.Context(), currentAccount(r).ID, query.Get("workerId"), query.Get("cursor"), limit)
	if err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
			writeAPIError(w, http.StatusBadRequest, "INVALID", err.Error())
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) getAgentRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	read := s.agentRuns.Get
	if r.URL.Query().Get("refreshArtifacts") == "true" {
		read = s.agentRuns.RefreshArtifacts
	}
	run, err := read(r.Context(), currentAccount(r).ID, r.PathValue("runId"))
	if err != nil {
		writeAgentArtifactError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) downloadAgentArtifact(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a, contents, err := s.agentRuns.DownloadArtifact(r.Context(), currentAccount(r).ID, r.PathValue("runId"), r.PathValue("artifactId"))
	if err != nil {
		writeAgentArtifactError(w, err)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = w.Write(contents)
}

func writeAgentArtifactError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, agentrun.ErrUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "WORKER_UNAVAILABLE", "report Worker is temporarily unavailable")
	case errors.Is(err, agentrun.ErrArtifactUnavailable):
		writeAPIError(w, http.StatusGone, "ARTIFACT_UNAVAILABLE", err.Error())
	default:
		writeMappedAPIError(w, err)
	}
}
