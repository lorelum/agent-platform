// catalog 域 HTTP 入口（review #112 F2 拆分自 server.go，纯移动零行为变更）：
// catalog profile CRUD、容器激活（异步 202 语义）、上游模型名单代理。
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"net/http"
	"strings"
	"time"
)

type catalogProfileRequest struct {
	ID            string          `json:"id"`
	Framework     string          `json:"framework"`
	Name          string          `json:"name"`
	Data          json.RawMessage `json:"data"`
	UpstreamAlias *string         `json:"upstreamAlias"`
}

type catalogProfileView struct {
	ID            string          `json:"id"`
	Framework     string          `json:"framework"`
	Name          string          `json:"name"`
	Data          json.RawMessage `json:"data"`
	UpstreamAlias *string         `json:"upstreamAlias"`
	UpdatedAt     string          `json:"updatedAt"`
}

type catalogProfileListResponse struct {
	Items []catalogProfileView `json:"items"`
}

func catalogProfileViewOf(profile agentconfig.CatalogProfile) (catalogProfileView, error) {
	if !agentconfig.IsJSONObject([]byte(profile.DataJSON)) {
		return catalogProfileView{}, errors.New("catalog profile data is not an object")
	}
	var alias *string
	if profile.UpstreamAlias != "" {
		a := profile.UpstreamAlias
		alias = &a
	}
	return catalogProfileView{ID: profile.ID, Framework: profile.Framework, Name: profile.Name, Data: json.RawMessage(profile.DataJSON), UpstreamAlias: alias, UpdatedAt: profile.UpdatedAt}, nil
}

func (s *Server) handleListCatalogProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.catalog.ListCatalogProfiles(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	items := make([]catalogProfileView, 0, len(profiles))
	for _, profile := range profiles {
		view, err := catalogProfileViewOf(profile)
		if err != nil {
			if s.logger != nil {
				s.logger.Error("decode catalog profile", "profile", profile.ID, "err", err)
			}
			writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
			return
		}
		items = append(items, view)
	}
	writeJSON(w, http.StatusOK, catalogProfileListResponse{Items: items})
}

func (s *Server) handleGetCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := s.catalog.GetCatalogProfile(r.Context(), r.PathValue("profileID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(profile)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func decodeCatalogProfile(w http.ResponseWriter, r *http.Request, requireID bool) (agentconfig.CatalogProfile, bool) {
	var req catalogProfileRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid catalog profile request")
		return agentconfig.CatalogProfile{}, false
	}
	if requireID && strings.TrimSpace(req.ID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "catalog profile id is required")
		return agentconfig.CatalogProfile{}, false
	}
	alias := ""
	if req.UpstreamAlias != nil {
		alias = strings.TrimSpace(*req.UpstreamAlias)
	}
	profile := agentconfig.CatalogProfile{ID: req.ID, Framework: req.Framework, Name: req.Name, DataJSON: string(req.Data), UpstreamAlias: alias}
	if err := agentconfig.ValidateCatalogSource(profile); err != nil {
		message := "catalog profile data must be renderable four-field entries"
		if errors.Is(err, apperr.ErrInvalid) {
			message = "upstreamAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)"
		}
		writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", message)
		return agentconfig.CatalogProfile{}, false
	}
	return profile, true
}

func (s *Server) handleCreateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := decodeCatalogProfile(w, r, true)
	if !ok {
		return
	}
	if err := s.catalog.CreateCatalogProfile(r.Context(), &profile); err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.create", "catalog_profile:"+profile.ID, map[string]any{"framework": profile.Framework, "name": profile.Name, "upstreamAlias": profile.UpstreamAlias})
	stored, err := s.catalog.GetCatalogProfile(r.Context(), profile.ID)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(stored)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleUpdateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := decodeCatalogProfile(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("profileID")
	profile.ID = id
	if err := s.catalog.UpdateCatalogProfile(r.Context(), id, &profile); err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.update", "catalog_profile:"+id, map[string]any{"framework": profile.Framework, "name": profile.Name, "upstreamAlias": profile.UpstreamAlias})
	stored, err := s.catalog.GetCatalogProfile(r.Context(), id)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(stored)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteCatalogProfile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("profileID")
	if err := s.catalog.DeleteCatalogProfile(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.delete", "catalog_profile:"+id, map[string]any{"status": "deleted"})
	w.WriteHeader(http.StatusNoContent)
}

// ---- Catalog 激活与上游名单（issue #111）----

type activateCatalogProfileRequest struct {
	ProfileID string `json:"profileId"`
}

// handleActivateCatalogProfile 激活 catalog profile（异步 202 语义）：受理
// 校验通过即返回，链体（DB 期望态 → CM patch → 文件确认、目录刷新及定向
// 原生 reload）在后台执行；失败或结果未知均保留 Pod，不回退重建。完成/失败经
// 审计事件（container.catalog.activated / failed）可查。
func (s *Server) handleActivateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	if s.agentconfig == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container orchestration unavailable")
		return
	}
	var req activateCatalogProfileRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid catalog profile activation request")
		return
	}
	if strings.TrimSpace(req.ProfileID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "profileId is required")
		return
	}
	containerID := r.PathValue("containerID")
	operationID := "op-" + newTraceID()
	if err := s.agentconfig.ActivateCatalogProfile(r.Context(), containerID, req.ProfileID, operationID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": containerID, "profileId": req.ProfileID, "status": "accepted", "operationId": operationID})
}

const expiredActivationReason = "application accepted but completion was not observed; the operation may still finish; no automatic replay"

type activationStatusSpec struct {
	latest          func(Catalog, context.Context, string) (agentconfig.CatalogActivationRecord, bool, error)
	byOperation     func(Catalog, context.Context, string, string) (agentconfig.CatalogActivationRecord, bool, error)
	readErrMsg      string
	acceptedAction  string
	activatedAction string
	failedAction    string
	pendingStatus   string
}

type observedActivation[R interface{ Status() string }] struct {
	containerID  string
	operationID  string
	found        bool
	matched      bool
	at           string
	status       string
	failedReason string
	hasReason    bool
	result       *R
	detailJSON   string
}

func observeActivation[R interface{ Status() string }](s *Server, w http.ResponseWriter, r *http.Request, spec activationStatusSpec) (observedActivation[R], bool) {
	if s.catalog == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "storage unavailable")
		return observedActivation[R]{}, false
	}
	containerID := r.PathValue("containerID")
	operationID, ok := operationIDQuery(r)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid operationId")
		return observedActivation[R]{}, false
	}
	if _, err := s.containers.GetContainer(r.Context(), containerID); err != nil {
		writeMappedAPIError(w, err)
		return observedActivation[R]{}, false
	}
	var (
		record agentconfig.CatalogActivationRecord
		found  bool
		err    error
	)
	if operationID != "" {
		record, found, err = spec.byOperation(s.catalog, r.Context(), containerID, operationID)
		if err == nil && !found {
			writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "operation not found")
			return observedActivation[R]{}, false
		}
	} else {
		record, found, err = spec.latest(s.catalog, r.Context(), containerID)
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", spec.readErrMsg)
		return observedActivation[R]{}, false
	}
	obs := observedActivation[R]{
		containerID: containerID,
		operationID: operationID,
		found:       found,
		status:      "none",
	}
	if !found {
		return obs, true
	}
	obs.at = record.CreatedAt
	obs.detailJSON = record.DetailJSON
	var detail struct {
		OperationID string `json:"operationId"`
		Result      *R     `json:"result"`
		Err         string `json:"err"`
		Unknown     bool   `json:"unknown"`
	}
	if json.Unmarshal([]byte(record.DetailJSON), &detail) != nil {
		detail.Result = nil
	}
	if obs.operationID == "" {
		obs.operationID = detail.OperationID
	}
	switch record.Action {
	case spec.acceptedAction:
		obs.matched = true
		obs.status = spec.pendingStatus
		if activationObservationExpired(record.CreatedAt) {
			obs.status = "unknown"
			obs.failedReason = expiredActivationReason
			obs.hasReason = true
		}
	case spec.activatedAction:
		obs.matched = true
		obs.status = "unknown"
		if detail.Result != nil {
			obs.result = detail.Result
			obs.status = (*detail.Result).Status()
		}
	case spec.failedAction:
		obs.matched = true
		obs.status = "failed"
		if detail.Unknown {
			obs.status = "unknown"
		}
		obs.failedReason = detail.Err
		obs.hasReason = true
	}
	return obs, true
}

// handleGetCatalogActivation exposes the latest audit evidence without inventing
// per-session success from historical process-restart records.
func (s *Server) handleGetCatalogActivation(w http.ResponseWriter, r *http.Request) {
	obs, ok := observeActivation[codex.CatalogActivation](s, w, r, activationStatusSpec{
		latest:          Catalog.LatestCatalogActivation,
		byOperation:     Catalog.LatestCatalogActivationByOperation,
		readErrMsg:      "read catalog activation status failed",
		acceptedAction:  "container.catalog.accepted",
		activatedAction: "container.catalog.activated",
		failedAction:    "container.catalog.failed",
		pendingStatus:   "activating",
	})
	if !ok {
		return
	}
	resp := map[string]any{"containerId": obs.containerID, "status": obs.status}
	if obs.operationID != "" {
		resp["operationId"] = obs.operationID
	}
	if obs.found {
		resp["at"] = obs.at
		var extra struct {
			Profile string `json:"profile"`
		}
		_ = json.Unmarshal([]byte(obs.detailJSON), &extra)
		if obs.matched {
			resp["profileId"] = extra.Profile
		}
		if obs.result != nil {
			resp["result"] = obs.result
		}
		if obs.hasReason {
			resp["failedReason"] = obs.failedReason
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// A bounded observation of append-only acceptance, not a claim of durable work.
func activationObservationExpired(createdAt string) bool {
	acceptedAt, err := time.Parse(time.DateTime, createdAt)
	return err != nil || time.Since(acceptedAt) >= 5*time.Minute
}

// Models reads are gateway-owned even without Kubernetes integration.
func (s *Server) handleUpstreamModels(w http.ResponseWriter, r *http.Request) {
	alias := strings.TrimSpace(r.URL.Query().Get("alias"))
	if alias != "" && !agentconfig.IsValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream alias")
		return
	}
	protocol := "responses"
	if vals, given := r.URL.Query()["protocol"]; given {
		if len(vals) != 1 {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "protocol must be given once")
			return
		}
		protocol = vals[0]
	}
	if protocol != "responses" && protocol != "chat" && protocol != "messages" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid query protocol")
		return
	}
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	view, err := gw.FetchUpstreamModels(r.Context(), alias, protocol)
	if err != nil {
		s.logUpstreamReadError("fetch upstream models", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
