package httpapi

import "net/http"

func (s *Server) handleProvidedModels(w http.ResponseWriter, r *http.Request) {
	protocol := r.URL.Query().Get("protocol")
	if protocol == "" {
		protocol = "responses"
	}
	if protocol != "responses" && protocol != "chat" && protocol != "messages" {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid protocol")
		return
	}
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	view, err := gw.ListProtocolUpstreams(r.Context(), protocol)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.URL.Path == "/v1/model-bindings" {
		groups := []map[string]string{}
		if view.ActiveAlias != nil {
			groups = append(groups, map[string]string{"alias": *view.ActiveAlias})
		}
		writeJSON(w, 200, map[string]any{"groups": groups, "activeAlias": view.ActiveAlias})
		return
	}
	alias := r.URL.Query().Get("alias")
	if alias != "" && (view.ActiveAlias == nil || alias != *view.ActiveAlias) {
		writeAPIError(w, 403, "FORBIDDEN", "only currently provided models are available")
		return
	}
	models, err := gw.FetchUpstreamModels(r.Context(), "", protocol)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, models)
}
