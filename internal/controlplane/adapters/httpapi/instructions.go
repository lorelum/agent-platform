package httpapi

import (
	"crypto/rand"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
	"net/http"
)

func (s *Server) handleInstructions(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		items, err := s.instructions.ListInstructions(r.Context())
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		statuses, err := s.listPublicCopyStatuses(r.Context(), "instruction", len(items))
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		type listItem struct {
			instructions.Instruction
			PublicCopyStatus *usecase.PublicCopyStatus `json:"publicCopyStatus,omitempty"`
		}
		views := make([]listItem, len(items))
		for i, item := range items {
			views[i] = listItem{Instruction: item, PublicCopyStatus: publicCopyStatusPtr(statuses, item.ID)}
		}
		writeJSON(w, 200, map[string]any{"items": views})
		return
	}
	s.saveInstruction(w, r, "")
}
func (s *Server) handleInstruction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("instructionID")
	switch r.Method {
	case "GET":
		v, err := s.instructions.GetInstruction(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, v)
	case "PUT":
		s.saveInstruction(w, r, id)
	case "DELETE":
		if err := s.instructions.DeleteInstruction(r.Context(), id); err != nil {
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
	value := instructions.Instruction{ID: id, Name: req.Name, Agent: req.Agent, Revision: req.Revision, Content: *req.Content}
	if !instructions.ValidInstruction(value) {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "nonempty name <=256 bytes, Codex/OMP agent and UTF-8 content <=64KiB without NUL required")
		return
	}
	v, err := s.instructions.SaveInstruction(r.Context(), value)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, code, v)
}
func (s *Server) handleInitialInstructionPreview(w http.ResponseWriter, r *http.Request) {
	if s.instructionsApp == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	p, err := s.instructionsApp.InitialInstructionPreview(r.Context(), r.PathValue("instructionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"agent": p.Agent, "configId": p.ConfigID, "confirmation": p.Confirmation, "path": p.Path,
		"snapshot": map[string]string{"name": p.Snapshot.Name, "content": p.Snapshot.Content},
	})
}
func (s *Server) handleContainerInstructions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == "GET" {
		items := []workerInstructionState{}
		for _, agent := range residentagents.Default().IDs() {
			v, err := s.instructions.GetContainerInstruction(r.Context(), id, agent)
			if err != nil {
				writeMappedAPIError(w, err)
				return
			}
			if v.Revision != 0 {
				items = append(items, instructionStateSummary(v))
			}
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if s.instructionsApp == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	var req instructions.InstructionRequest
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "instruction request required")
		return
	}
	if r.PathValue("action") == "preview" {
		p, err := s.instructionsApp.InstructionPreview(r.Context(), id, req)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		result := map[string]any{"confirmation": p.Confirmation, "agent": p.Agent, "clear": p.Clear, "reload": p.Reload, "path": p.Path, "warning": p.Warning}
		if p.Snapshot != nil {
			result["configId"] = p.ConfigID
			result["snapshot"] = map[string]string{"name": p.Snapshot.Name, "content": p.Snapshot.Content}
		}
		writeJSON(w, 200, result)
		return
	}
	if r.PathValue("action") != "" {
		s.handleNotFound(w, r)
		return
	}
	op, err := s.instructionsApp.ApplyInstruction(r.Context(), id, req)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 202, instructionOperationSummary(op))
}
