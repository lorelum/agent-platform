// OMP profile, credential-safe export and bounded provider discovery endpoints,
// plus the per-instance apply/status chain (ADR 0031).
package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/lorelum/agent-platform/internal/agents/omp"
	"github.com/lorelum/agent-platform/internal/ompconfig"
)

type ompConfigRequest struct {
	ID         string `json:"id,omitempty"`
	Name       string `json:"name"`
	ConfigYAML string `json:"configYAML"`
	ModelsYAML string `json:"modelsYAML"`
}

type ompConfigView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ConfigYAML string `json:"configYAML"`
	ModelsYAML string `json:"modelsYAML"`
	Version    int64  `json:"version"`
	UpdatedAt  string `json:"updatedAt"`
}

type ompConfigListResponse struct {
	Items []ompConfigView `json:"items"`
}

type ompApplyRequest struct {
	OMPConfigID string `json:"ompConfigId,omitempty"`
}

type ompApplyView struct {
	ContainerID string `json:"containerId"`
	Status      string `json:"status"`
	OMPConfigID string `json:"ompConfigId"`
	Version     int64  `json:"version"`
}

type ompStatusView struct {
	ContainerID  string          `json:"containerId"`
	Status       string          `json:"status"`
	OMPConfigID  string          `json:"ompConfigId,omitempty"`
	Version      int64           `json:"version,omitempty"`
	At           string          `json:"at,omitempty"`
	Result       *omp.Activation `json:"result,omitempty"`
	FailedReason string          `json:"failedReason,omitempty"`
}

func ompViewOf(profile ompconfig.Profile) ompConfigView {
	return ompConfigView{
		ID: profile.ID, Name: profile.Name, ConfigYAML: profile.ConfigYAML, ModelsYAML: profile.ModelsYAML,
		Version: profile.Version, UpdatedAt: profile.UpdatedAt,
	}
}

func (s *Server) ompServiceOrError(w http.ResponseWriter) (*ompconfig.Service, bool) {
	if s.omp == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "OMP configuration unavailable")
		return nil, false
	}
	return s.omp, true
}

func credentialsIncluded(w http.ResponseWriter, r *http.Request) (bool, bool) {
	values, given := r.URL.Query()["credentials"]
	if !given {
		return false, true
	}
	if len(values) != 1 || values[0] != "include" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "credentials must be absent or exactly include")
		return false, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return true, true
}

func (s *Server) handleListOMPConfigs(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	profiles, err := service.List(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	items := make([]ompConfigView, 0, len(profiles))
	for _, profile := range profiles {
		items = append(items, ompViewOf(profile))
	}
	writeJSON(w, http.StatusOK, ompConfigListResponse{Items: items})
}

func decodeOMPConfigRequest(w http.ResponseWriter, r *http.Request) (ompConfigRequest, bool) {
	var req ompConfigRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid OMP configuration request")
		return ompConfigRequest{}, false
	}
	return req, true
}

func (s *Server) handleCreateOMPConfig(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	req, ok := decodeOMPConfigRequest(w, r)
	if !ok {
		return
	}
	profile, err := service.Create(r.Context(), ompconfig.WriteRequest{ID: req.ID, Name: req.Name, ConfigYAML: req.ConfigYAML, ModelsYAML: req.ModelsYAML})
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "omp_config.create", "omp_config:"+profile.ID, map[string]any{"name": profile.Name, "version": profile.Version})
	writeJSON(w, http.StatusCreated, ompViewOf(profile))
}

func (s *Server) handleGetOMPConfig(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	include, ok := credentialsIncluded(w, r)
	if !ok {
		return
	}
	profile, err := service.Get(r.Context(), r.PathValue("configID"), include)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if include {
		w.Header().Set("Cache-Control", "no-store")
	}
	writeJSON(w, http.StatusOK, ompViewOf(profile))
}

func (s *Server) handleUpdateOMPConfig(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	req, ok := decodeOMPConfigRequest(w, r)
	if !ok {
		return
	}
	id := r.PathValue("configID")
	profile, err := service.Update(r.Context(), id, ompconfig.WriteRequest{Name: req.Name, ConfigYAML: req.ConfigYAML, ModelsYAML: req.ModelsYAML})
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "omp_config.update", "omp_config:"+id, map[string]any{"name": profile.Name, "version": profile.Version})
	writeJSON(w, http.StatusOK, ompViewOf(profile))
}

func (s *Server) handleDeleteOMPConfig(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	id := r.PathValue("configID")
	if err := service.Delete(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "omp_config.delete", "omp_config:"+id, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleExportOMPConfig(w http.ResponseWriter, r *http.Request) {
	// Export never caches, including error responses.
	w.Header().Set("Cache-Control", "no-store")
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	include, ok := credentialsIncluded(w, r)
	if !ok {
		return
	}
	id := r.PathValue("configID")
	w.Header().Set("Content-Disposition", `attachment; filename="omp-`+id+`.json"`)
	profile, err := service.Get(r.Context(), id, include)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ompViewOf(profile))
}

func (s *Server) handleDiscoverOMPModels(w http.ResponseWriter, r *http.Request) {
	service, ok := s.ompServiceOrError(w)
	if !ok {
		return
	}
	var req struct {
		ProviderID string `json:"providerId,omitempty"`
	}
	if err := decodeOptionalJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid discovery request")
		return
	}
	providerID, models, err := service.DiscoverModels(r.Context(), r.PathValue("configID"), strings.TrimSpace(req.ProviderID))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providerId": providerID, "models": models})
}

func (s *Server) handleApplyOMPConfig(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container orchestration unavailable")
		return
	}
	var req ompApplyRequest
	if err := decodeOptionalJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid OMP apply request")
		return
	}
	containerID := r.PathValue("containerID")
	applied, err := s.creator.ApplyOMPConfig(r.Context(), containerID, strings.TrimSpace(req.OMPConfigID))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ompApplyView{ContainerID: containerID, Status: "accepted", OMPConfigID: applied.ConfigID, Version: applied.Version})
}

func (s *Server) handleOMPConfigStatus(w http.ResponseWriter, r *http.Request) {
	containerID := r.PathValue("containerID")
	if _, err := s.store.GetContainer(r.Context(), containerID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view := ompStatusView{ContainerID: containerID, Status: "none"}
	record, found, err := s.store.LatestOMPActivation(r.Context(), containerID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "read OMP application status failed")
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, view)
		return
	}
	view.At = record.CreatedAt
	var detail struct {
		OMPConfigID string          `json:"ompConfigId"`
		Version     int64           `json:"version"`
		Result      *omp.Activation `json:"result"`
		Err         string          `json:"err"`
		Unknown     bool            `json:"unknown"`
	}
	if json.Unmarshal([]byte(record.DetailJSON), &detail) != nil {
		detail.Result = nil
	}
	view.OMPConfigID = detail.OMPConfigID
	view.Version = detail.Version
	switch record.Action {
	case "container.omp.accepted":
		view.Status = "applying"
		if activationObservationExpired(record.CreatedAt) {
			view.Status = "unknown"
			view.FailedReason = "application accepted but completion was not observed; the operation may still finish; no automatic replay"
		}
	case "container.omp.activated":
		view.Status = "unknown"
		if detail.Result != nil {
			view.Result = detail.Result
			view.Status = detail.Result.Status()
		}
	case "container.omp.failed":
		view.Status = "failed"
		if detail.Unknown {
			view.Status = "unknown"
		}
		view.FailedReason = detail.Err
	}
	writeJSON(w, http.StatusOK, view)
}

// decodeOptionalJSON accepts an absent/empty body for optional request objects.
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	if r.ContentLength > limit {
		return errors.New("request body too large")
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request contains multiple JSON values")
		}
		return err
	}
	return nil
}
