package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
)

func (s *Server) handleNativePlugins(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeAPIError(w, 503, "INTERNAL", "Native plugins unavailable")
		return
	}
	id, agent := r.PathValue("containerID"), r.PathValue("agent")
	if r.Method == http.MethodGet {
		out, err := s.plugins.List(r.Context(), id, agent)
		if err != nil { writeMappedAPIError(w, err); return }
		writeJSON(w, 200, out)
		return
	}
	var req struct {
		plugins.Request
		Confirmed *bool `json:"confirmed"`
	}
	if decodeLimitedJSON(w, r, &req, 32<<10) != nil || req.Confirmed == nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "Native plugin request and confirmation required")
		return
	}
	req.Request.Confirmed = *req.Confirmed
	// Marketplace registration is reserved for saved-entry installation.
	if req.Marketplace != "" || req.MarketplaceName != "" {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "Use saved plugin installation")
		return
	}
	out, err := s.plugins.Apply(r.Context(), id, agent, req.Request)
	if err != nil { writeMappedAPIError(w, err); return }
	writeJSON(w, 200, out)
}
func (s *Server) handleNativeHookReview(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeAPIError(w, 503, "INTERNAL", "Native plugins unavailable")
		return
	}
	var req plugins.ReviewRequest
	if decodeLimitedJSON(w, r, &req, 32<<10) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "Native hook key and current hash required")
		return
	}
	out, err := s.plugins.Review(r.Context(), r.PathValue("containerID"), r.PathValue("agent"), req)
	if err != nil { writeMappedAPIError(w, err); return }
	writeJSON(w, 200, out)
}

func (s *Server) handlePluginSources(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil { writeAPIError(w,503,"INTERNAL","Plugin library unavailable"); return }
	if r.Method == http.MethodGet {
		items,err:=s.plugins.Sources(r.Context(),r.URL.Query().Get("agent"))
		if err!=nil { writeMappedAPIError(w,err); return }
		writeJSON(w,200,struct { Items []plugins.LibrarySource `json:"items"` }{items}); return
	}
	var req struct { Agent string `json:"agent"`; URL string `json:"url"` }
	if decodeLimitedJSON(w,r,&req,32<<10)!=nil { writeAPIError(w,400,"INVALID_ARGUMENT","Plugin source required"); return }
	out,err:=s.plugins.AddSource(r.Context(),req.Agent,req.URL)
	if err != nil {
		if errors.Is(err, apperr.ErrInvalid) { writeAPIError(w, 400, "INVALID_ARGUMENT", err.Error()) } else { writeMappedAPIError(w, err) }
		return
	}
	writeJSON(w,201,out)
}
func (s *Server) handleDeletePluginSource(w http.ResponseWriter,r *http.Request) {
	if s.plugins == nil { writeAPIError(w,503,"INTERNAL","Plugin library unavailable"); return }
	revision,err:=strconv.ParseInt(r.URL.Query().Get("revision"),10,64)
	if err!=nil || revision<1 { writeAPIError(w,400,"INVALID_ARGUMENT","Positive source revision required"); return }
	if name:=r.PathValue("pluginName"); name!="" { err=s.plugins.RemoveEntry(r.Context(),r.PathValue("sourceID"),name,revision) } else { err=s.plugins.RemoveSource(r.Context(),r.PathValue("sourceID"),revision) }
	if err!=nil { writeMappedAPIError(w,err); return }; w.WriteHeader(http.StatusNoContent)
}
func (s *Server) handleInstallSavedPlugin(w http.ResponseWriter,r *http.Request) {
	if s.plugins == nil { writeAPIError(w,503,"INTERNAL","Plugin library unavailable"); return }
	var req struct { SourceID string `json:"sourceId"`; Plugin string `json:"plugin"`; Confirmed bool `json:"confirmed"` }
	if decodeLimitedJSON(w,r,&req,32<<10)!=nil { writeAPIError(w,400,"INVALID_ARGUMENT","Saved plugin and confirmation required"); return }
	out,err:=s.plugins.Install(r.Context(),r.PathValue("containerID"),r.PathValue("agent"),req.SourceID,req.Plugin,req.Confirmed)
	if err!=nil { writeMappedAPIError(w,err); return }; writeJSON(w,200,out)
}
