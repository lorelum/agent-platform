package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"net/http"
)

func (s *Server) SetLarkService(service *connections.LarkService) { s.lark = service }
func (s *Server) larkRoutes() {
	s.mux.Handle("/v1/lark-configs", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkConfigs, "POST": s.handleLarkConfigs})))
	s.mux.Handle("/v1/lark-configs/{configID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"PUT": s.handleLarkConfigs, "DELETE": s.handleLarkConfigs})))
	s.mux.Handle("/v1/containers/{containerID}/lark", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkWorker, "PUT": s.handleLarkWorker})))
	s.mux.Handle("/v1/containers/{containerID}/lark/logout", s.requireBusiness(methodHandler("POST", s.handleLarkWorker)))
	s.mux.Handle("/v1/containers/{containerID}/lark/authorizations/{attemptID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleLarkWorker, "PUT": s.handleLarkWorker, "DELETE": s.handleLarkWorker})))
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
		items, err := s.lark.List(ctx)
		if err != nil {
			writeConnectionError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if r.Method == http.MethodDelete {
		if err := s.lark.Delete(ctx, id); err != nil {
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
	result, err := s.lark.Save(ctx, id, req)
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
	if r.Method == http.MethodPut && attempt == "" {
		var req struct {
			ConfigID *string `json:"configId"`
		}
		if decodeLimitedJSON(w, r, &req, 16<<10) != nil || req.ConfigID == nil {
			writeAPIError(w, 400, "INVALID_ARGUMENT", "configId is required; empty removes Lark")
			return
		}
		result, err := s.lark.Inject(ctx, id, *req.ConfigID)
		if errors.Is(err, connections.ErrLarkLoginBusy) {
			writeAPIError(w, 409, "CONFLICT", connections.ErrLarkLoginBusy.Error())
			return
		}
		if err != nil {
			writeConnectionError(w, err)
			return
		}
		s.recordAudit(ctx, "lark.inject", "container:"+id, map[string]any{"configId": result.ConfigID, "delivery": result.Delivery})
		writeJSON(w, 200, result)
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
		action = "logout"
	}
	out, err := s.lark.Native(ctx, id, action, params)
	if err != nil {
		writeConnectionError(w, err)
		return
	}
	if r.Method != http.MethodGet {
		s.recordAudit(ctx, "lark."+action, "container:"+id, map[string]any{"configId": params["configId"], "attemptId": attempt})
	}
	writeJSON(w, 200, out)
}
