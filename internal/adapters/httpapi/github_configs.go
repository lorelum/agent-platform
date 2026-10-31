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
	items, err := s.github.List(r.Context())
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "ghVersion": connections.Version})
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
	view, err := s.github.Check(r.Context(), id)
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	s.recordAudit(r.Context(), "github_config.check", "github_config:"+id, map[string]any{"accountId": view.AccountID})
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGitHubAuthorization(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.github == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "GitHub authorization unavailable")
		return
	}
	id := r.PathValue("attemptID")
	var result connections.Authorization
	var err error
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Name     string `json:"name"`
			ConfigID string `json:"configId"`
		}
		if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
			writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid GitHub authorization request")
			return
		}
		result, err = s.github.StartAuthorization(r.Context(), id, req.Name, req.ConfigID)
	case http.MethodDelete:
		result, err = s.github.CancelAuthorization(id)
	default:
		result, err = s.github.Authorization(id)
	}
	if err != nil {
		writeGitHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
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
