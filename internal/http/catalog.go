// catalog 域 HTTP 入口（review #112 F2 拆分自 server.go，纯移动零行为变更）：
// catalog profile CRUD、容器激活（异步 202 语义）、上游模型名单代理。
package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/storage"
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

func catalogProfileViewOf(profile storage.CatalogProfile) (catalogProfileView, error) {
	if !storage.IsJSONObject([]byte(profile.DataJSON)) {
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
	profiles, err := s.store.ListCatalogProfiles(r.Context())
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
	profile, err := s.store.GetCatalogProfile(r.Context(), r.PathValue("profileID"))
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

func decodeCatalogProfile(w http.ResponseWriter, r *http.Request, requireID bool) (storage.CatalogProfile, bool) {
	var req catalogProfileRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid catalog profile request")
		return storage.CatalogProfile{}, false
	}
	if requireID && strings.TrimSpace(req.ID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "catalog profile id is required")
		return storage.CatalogProfile{}, false
	}
	// 渲染级校验前移（#111 / review #112 F1 全深度）：codex data 必须完整可
	// 渲染——只 Parse 会放行零值字段条目，入库后经 reconcile 修 CM 但不重启
	// pod 形成静默半完成。framework 非 codex 不校验（未来框架的 data 语义
	// 未定，激活/绑定时 lifecycle 再 fail-closed）。
	if req.Framework == "codex" {
		if err := codex.ValidateCatalogData(string(req.Data)); err != nil {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile data must be renderable four-field entries")
			return storage.CatalogProfile{}, false
		}
	}
	alias := ""
	if req.UpstreamAlias != nil {
		alias = strings.TrimSpace(*req.UpstreamAlias)
		// 形状即 Secret 键名形状（ADR 0010）：非法直接 422，不落到存储层再拒。
		if alias != "" && !storage.IsValidUpstreamAlias(alias) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "upstreamAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
			return storage.CatalogProfile{}, false
		}
	}
	return storage.CatalogProfile{ID: req.ID, Framework: req.Framework, Name: req.Name, DataJSON: string(req.Data), UpstreamAlias: alias}, true
}

func (s *Server) handleCreateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := decodeCatalogProfile(w, r, true)
	if !ok {
		return
	}
	if err := s.store.CreateCatalogProfile(r.Context(), &profile); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.create", "catalog_profile:"+profile.ID, map[string]any{"framework": profile.Framework, "name": profile.Name, "upstreamAlias": profile.UpstreamAlias})
	stored, err := s.store.GetCatalogProfile(r.Context(), profile.ID)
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
	if err := s.store.UpdateCatalogProfile(r.Context(), id, &profile); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.update", "catalog_profile:"+id, map[string]any{"framework": profile.Framework, "name": profile.Name, "upstreamAlias": profile.UpstreamAlias})
	stored, err := s.store.GetCatalogProfile(r.Context(), id)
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
	if err := s.store.DeleteCatalogProfile(r.Context(), id); err != nil {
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
	if s.creator == nil {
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
	if err := s.creator.ActivateCatalogProfileWithOperation(r.Context(), containerID, req.ProfileID, operationID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": containerID, "profileId": req.ProfileID, "status": "accepted", "operationId": operationID})
}

// handleGetCatalogActivation exposes the latest audit evidence without inventing
// per-session success from historical process-restart records.
func (s *Server) handleGetCatalogActivation(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "storage unavailable")
		return
	}
	containerID := r.PathValue("containerID")
	operationID, ok := operationIDQuery(r)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid operationId")
		return
	}
	if _, err := s.store.GetContainer(r.Context(), containerID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	resp := map[string]any{"containerId": containerID, "status": "none"}
	if operationID != "" {
		resp["operationId"] = operationID
	}
	var (
		rec   storage.CatalogActivationRecord
		found bool
		err   error
	)
	if operationID != "" {
		rec, found, err = s.store.LatestCatalogActivationByOperation(r.Context(), containerID, operationID)
		if err == nil && !found {
			writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "operation not found")
			return
		}
	} else {
		rec, found, err = s.store.LatestCatalogActivation(r.Context(), containerID)
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "read catalog activation status failed")
		return
	}
	if found {
		resp["at"] = rec.CreatedAt
		var d struct {
			OperationID string                   `json:"operationId"`
			Profile     string                   `json:"profile"`
			Result      *codex.CatalogActivation `json:"result"`
			Err         string                   `json:"err"`
			Unknown     bool                     `json:"unknown"`
		}
		if json.Unmarshal([]byte(rec.DetailJSON), &d) != nil {
			d.Result = nil
		}
		if _, set := resp["operationId"]; !set && d.OperationID != "" {
			resp["operationId"] = d.OperationID
		}
		switch rec.Action {
		case "container.catalog.accepted":
			resp["status"] = "activating"
			resp["profileId"] = d.Profile
			if activationObservationExpired(rec.CreatedAt) {
				resp["status"] = "unknown"
				resp["failedReason"] = "application accepted but completion was not observed; the operation may still finish; no automatic replay"
			}
		case "container.catalog.activated":
			resp["status"] = "unknown"
			resp["profileId"] = d.Profile
			if d.Result != nil {
				resp["status"] = d.Result.Status()
				resp["result"] = d.Result
			}
		case "container.catalog.failed":
			resp["status"] = "failed"
			if d.Unknown {
				resp["status"] = "unknown"
			}
			resp["profileId"] = d.Profile
			resp["failedReason"] = d.Err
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
	if alias != "" && !storage.IsValidUpstreamAlias(alias) {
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
