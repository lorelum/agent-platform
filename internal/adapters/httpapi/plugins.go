package httpapi

import (
	"net/http"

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
