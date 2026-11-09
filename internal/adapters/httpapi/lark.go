package httpapi

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"net/http"
)

func (s *Server) SetLarkApplication(a *controlplane.LarkApplication) { s.lark = a }
func (s *Server) larkRoutes() {
	s.mux.Handle("/v1/lark-configs", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkConfigs, "POST": s.handleLarkConfigs})))
	s.mux.Handle("/v1/lark-configs/{configID}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{"PUT": s.handleLarkConfigs, "DELETE": s.handleLarkConfigs})))
	s.mux.Handle("/v1/containers/{containerID}/lark", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkWorker, "PUT": s.handleLarkWorker})))
	s.mux.Handle("/v1/containers/{containerID}/lark/check", s.requireAuth(methodHandler("POST", s.handleLarkWorker)))
	s.mux.Handle("/v1/containers/{containerID}/lark/logout", s.requireAuth(methodHandler("POST", s.handleLarkWorker)))
	s.mux.Handle("/v1/containers/{containerID}/lark/authorizations/{attemptID}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkWorker, "PUT": s.handleLarkWorker, "DELETE": s.handleLarkWorker})))
}
func (s *Server) handleLarkConfigs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.lark == nil {
		writeAPIError(w, 503, "INTERNAL", "Lark unavailable")
		return
	}
	ctx := r.Context()
	id := r.PathValue("configID")
	if r.Method == http.MethodGet {
		items, err := s.lark.Configs.List(ctx)
		if err != nil {
			writeConnectionError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items, "version": connections.LarkVersion})
		return
	}
	if r.Method == http.MethodDelete {
		if err := s.lark.Configs.Delete(ctx, id); err != nil {
			writeConnectionError(w, err)
			return
		}
		s.recordAudit(ctx, "lark_config.delete", "lark_config:"+id, nil)
		w.WriteHeader(204)
		return
	}
	var req connections.LarkWrite
	if decodeLimitedJSON(w, r, &req, 16<<10) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid Lark application")
		return
	}
	result, err := s.lark.Configs.Save(ctx, id, req)
	if err != nil {
		writeConnectionError(w, err)
		return
	}
	s.recordAudit(ctx, "lark_config.save", "lark_config:"+result.ID, map[string]any{"appId": result.AppID})
	writeJSON(w, 200, result)
}
func (s *Server) handleLarkWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.lark == nil {
		writeAPIError(w, 503, "INTERNAL", "Lark unavailable")
		return
	}
	ctx := r.Context()
	id := r.PathValue("containerID")
	attempt := r.PathValue("attemptID")
	c, err := s.containers.GetContainer(ctx, id)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == http.MethodPut && attempt == "" {
		var req struct {
			ConfigID    string `json:"configId"`
			Revision    int64  `json:"revision"`
			Maintenance bool   `json:"maintenance"`
		}
		if decodeLimitedJSON(w, r, &req, 16<<10) != nil {
			writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid Lark selection")
			return
		}
		accepted, err := s.lark.Select(ctx, id, req.ConfigID, req.Revision, req.Maintenance)
		if err != nil {
			writeConnectionError(w, err)
			return
		}
		writeJSON(w, 202, map[string]any{"configId": req.ConfigID, "revision": accepted.DesiredRevision, "projection": "pending", "adoption": "unknown"})
		return
	}
	if c.Status != "running" {
		if r.Method == http.MethodGet && attempt == "" {
			selected, err := s.lark.Configs.Selected(ctx, id)
			if err != nil {
				writeMappedAPIError(w, err)
				return
			}
			writeJSON(w, 200, map[string]any{"configId": selected.ID, "appId": selected.AppID, "program": "unknown", "application": "not_running", "secretProjection": "unknown", "adoption": "unknown", "defaultAs": "unknown", "busy": false, "bot": map[string]any{"status": "unknown", "available": false}, "user": map[string]any{"status": "unknown", "available": false}})
			return
		}
		writeMappedAPIError(w, fmt.Errorf("worker not running: %w", apperr.ErrConflict))
		return
	}
	params := map[string]any{}
	action := "status"
	if attempt != "" {
		params["attemptId"] = attempt
		switch r.Method {
		case http.MethodPut:
			var req struct {
				Scopes []string `json:"scopes"`
			}
			if decodeLimitedJSON(w, r, &req, 16<<10) != nil {
				writeAPIError(w, 400, "INVALID_ARGUMENT", "explicit scopes required")
				return
			}
			params["scopes"] = req.Scopes
			action = "login"
		case http.MethodDelete:
			action = "cancel"
		default:
			action = "authorization"
		}
	} else if r.Method == http.MethodPost {
		if r.URL.Path[len(r.URL.Path)-6:] == "logout" {
			action = "logout"
		} else {
			action = "check"
			var req struct {
				Identity string `json:"identity"`
			}
			if decodeLimitedJSON(w, r, &req, 16<<10) != nil || (req.Identity != "bot" && req.Identity != "user") {
				writeAPIError(w, 400, "INVALID_ARGUMENT", "bot or user identity required")
				return
			}
			params["identity"] = req.Identity
		}
	}
	out, err := s.lark.Configs.Native(ctx, id, action, params)
	if err != nil {
		writeConnectionError(w, err)
		return
	}
	if r.Method != http.MethodGet {
		s.recordAudit(ctx, "lark."+action, "container:"+id, map[string]any{"configId": params["configId"], "attemptId": attempt})
	}
	writeJSON(w, 200, out)
}
