package http

import (
	"crypto/rand"
	"net/http"

	"github.com/lorelum/agent-platform/internal/resident"
	"github.com/lorelum/agent-platform/internal/storage"
)

func (s *Server) handleInstructions(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		items, err := s.store.ListInstructions(r.Context())
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	s.saveInstruction(w, r, "")
}
func (s *Server) handleInstruction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("instructionID")
	switch r.Method {
	case "GET":
		v, err := s.store.GetInstruction(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case "PUT":
		s.saveInstruction(w, r, id)
	case "DELETE":
		if err := s.store.DeleteInstruction(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
	}
}
func (s *Server) saveInstruction(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Name     string  `json:"name"`
		Agent    string  `json:"agent"`
		Revision int64   `json:"revision"`
		Content  *string `json:"content"`
	}
	if decodeLimitedJSON(w, r, &req, 512<<10) != nil || req.Content == nil || (id == "" && req.Revision != 0) || (id != "" && req.Revision < 1) {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "name, agent, explicit content and current revision required; content <=64KiB")
		return
	}
	code := 200
	if id == "" {
		id = "instructions-" + rand.Text()
		code = 201
	}
	value := storage.Instruction{ID: id, Name: req.Name, Agent: req.Agent, Revision: req.Revision, Content: *req.Content}
	if !storage.ValidInstruction(value) {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "nonempty name <=256 bytes, Codex/OMP agent and UTF-8 content <=64KiB without NUL required")
		return
	}
	v, err := s.store.SaveInstruction(r.Context(), value)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, code, v)
}
func (s *Server) handleInitialInstructionPreview(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	p, err := s.creator.InitialInstructionPreview(r.Context(), r.PathValue("instructionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, p)
}
func (s *Server) handleContainerInstructions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if _, err := s.store.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == "GET" {
		items := []storage.ContainerInstruction{}
		for _, agent := range []string{"codex", "omp"} {
			v, err := s.store.GetContainerInstruction(r.Context(), id, agent)
			if err != nil {
				writeMappedAPIError(w, err)
				return
			}
			if v.Revision != 0 {
				items = append(items, v)
			}
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if s.creator == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	var req resident.InstructionRequest
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "instruction request required")
		return
	}
	if r.PathValue("action") == "preview" {
		p, err := s.creator.InstructionPreview(r.Context(), id, req)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, p)
		return
	}
	if r.PathValue("action") != "" {
		s.handleNotFound(w, r)
		return
	}
	op, err := s.creator.ApplyInstruction(r.Context(), id, req)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 202, op)
}
