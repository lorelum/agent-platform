package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"net/http"
)

func writeGitHubError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, connections.ErrUnavailable):
		writeAPIError(w, 503, "INTERNAL", err.Error())
	case errors.Is(err, apperr.ErrInvalid):
		writeAPIError(w, 400, "INVALID_ARGUMENT", err.Error())
	case errors.Is(err, apperr.ErrConflict):
		writeAPIError(w, 409, "CONFLICT", err.Error())
	default:
		writeMappedAPIError(w, err)
	}
}
func (s *Server) SetGitHubConfigService(service *connections.Service) { s.github = service }
func (s *Server) handleGitHubConfigs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.github == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "GitHub configuration unavailable")
		return
	}
	if r.Method == http.MethodGet {
		items, err := s.github.List(r.Context())
		if err != nil {
			writeGitHubError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "ghVersion": connections.Version})
		return
	}
	var req struct {
		Name string `json:"name"`
		PAT  string `json:"pat"`
	}
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid GitHub configuration request")
		return
	}
	profile, err := s.github.Create(r.Context(), req.Name, req.PAT)
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	s.recordAudit(r.Context(), "github_config.create", "github_config:"+profile.ID, map[string]any{"accountId": profile.AccountID})
	writeJSON(w, http.StatusCreated, profile)
}
func (s *Server) handleGitHubConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.github == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "GitHub configuration unavailable")
		return
	}
	id := r.PathValue("configID")
	if r.Method == http.MethodDelete {
		if err := s.github.Delete(r.Context(), id); err != nil {
			writeGitHubError(w, err)
			return
		}
		s.recordAudit(r.Context(), "github_config.delete", "github_config:"+id, nil)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var view connections.View
	var err error
	if r.PathValue("action") == "check" {
		view, err = s.github.Check(r.Context(), id)
	} else if r.PathValue("action") == "rotate" {
		var req struct {
			PAT string `json:"pat"`
		}
		if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid PAT replacement request")
			return
		}
		view, err = s.github.Rotate(r.Context(), id, req.PAT)
	} else {
		s.handleNotFound(w, r)
		return
	}
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	s.recordAudit(r.Context(), "github_config."+r.PathValue("action"), "github_config:"+id, map[string]any{"accountId": view.AccountID})
	writeJSON(w, http.StatusOK, view)
}
func (s *Server) handleWorkerGitHub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == http.MethodGet {
		selected, err := s.connections.ContainerGitHubConfig(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"configId": selected})
		return
	}
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "resident operations unavailable")
		return
	}
	var req struct {
		ConfigID    *string `json:"configId"`
		Revision    *int64  `json:"revision"`
		Maintenance bool    `json:"maintenance"`
	}
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || req.ConfigID == nil || req.Revision == nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "configId (empty disconnects), revision and maintenance=true are required")
		return
	}
	if err := s.creator.SelectGitHubConfig(r.Context(), id, *req.ConfigID, *req.Revision, req.Maintenance); err != nil {
		writeResidentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"configId": *req.ConfigID})
}
