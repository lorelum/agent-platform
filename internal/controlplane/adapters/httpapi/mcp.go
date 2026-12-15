package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

func (s *Server) handleMCPSources(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeAPIError(w, 503, "INTERNAL", "MCP unavailable")
		return
	}
	if r.Method == "GET" {
		items, err := s.mcp.List(r.Context())
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		statuses, err := s.listPublicCopyStatuses(r.Context(), "mcp", len(items))
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		type listItem struct {
			mcpprojection.Source
			PublicCopy       bool                      `json:"publicCopy,omitempty"`
			PublicCopyStatus *usecase.PublicCopyStatus `json:"publicCopyStatus,omitempty"`
		}
		views := make([]listItem, len(items))
		for i, item := range items {
			views[i] = listItem{
				Source:           item,
				PublicCopy:       item.CopyOf != "",
				PublicCopyStatus: publicCopyStatusPtr(statuses, item.ID),
			}
		}
		writeJSON(w, 200, map[string]any{"items": views})
		return
	}
	s.saveMCPSource(w, r, "")
}
func (s *Server) handleMCPSource(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeAPIError(w, 503, "INTERNAL", "MCP unavailable")
		return
	}
	id := r.PathValue("sourceID")
	switch r.Method {
	case "GET":
		value, err := s.mcp.Get(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, value)
	case "PUT":
		s.saveMCPSource(w, r, id)
	case "DELETE":
		revision, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
		if err != nil || revision < 1 {
			writeAPIError(w, 400, "INVALID_ARGUMENT", "current revision required")
			return
		}
		if err := s.mcp.Delete(r.Context(), id, revision); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
	}
}
func (s *Server) saveMCPSource(w http.ResponseWriter, r *http.Request, id string) {
	var value mcpprojection.Source
	if decodeLimitedJSON(w, r, &value, mcpprojection.MaxBytes) != nil || (id == "" && (value.ID != "" || value.Revision != 0)) || (id != "" && (value.Revision < 1 || (value.ID != "" && value.ID != id))) {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "MCP connection and current revision required")
		return
	}
	value.ID = id
	out, err := s.mcp.Save(r.Context(), value)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	code := 200
	if id == "" {
		code = 201
	}
	writeJSON(w, code, out)
}
func (s *Server) handleWorkerMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeAPIError(w, 503, "INTERNAL", "MCP unavailable")
		return
	}
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == "GET" {
		state, err := s.mcp.State(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, state)
		return
	}
	var req mcp.Request
	if decodeLimitedJSON(w, r, &req, mcpprojection.MaxBytes) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "MCP application request required")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/preview") {
		preview, err := s.mcp.Preview(r.Context(), id, req)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, preview)
		return
	}
	op, err := s.mcp.Apply(r.Context(), id, req)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 202, op)
}

func (s *Server) handleWorkerMCPNative(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		writeAPIError(w, 503, "INTERNAL", "MCP unavailable")
		return
	}
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	state, err := s.mcp.Native(r.Context(), id, r.URL.Query().Get("agent"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, state)
}
