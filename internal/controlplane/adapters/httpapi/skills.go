package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/github"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"net/http"
)

func (s *Server) handleSkillImport(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "preview" && action != "import" {
		s.handleNotFound(w, r)
		return
	}
	var req skills.ImportRequest
	if err := decodeLimitedJSON(w, r, &req, 24<<20); err != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid import (HTTP body limit 24 MiB)")
		return
	}
	preview := r.PathValue("action") == "preview"
	result, err := s.skillContent.PrepareImport(r.Context(), req, preview, github.FetchGitHub)
	if err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
			writeAPIError(w, 400, "INVALID_ARGUMENT", err.Error())
		} else {
			writeMappedAPIError(w, err)
		}
		return
	}
	if preview {
		writeJSON(w, 200, map[string]any{"candidates": result.Candidates, "source": result.Source})
		return
	}
	writeJSON(w, 200, map[string]any{"items": result.Items})
}
func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	items, err := s.skills.ListSkills(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	statuses, err := s.listPublicCopyStatuses(r.Context(), "skill", len(items))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	type listItem struct {
		skills.Skill
		PublicCopyStatus *usecase.PublicCopyStatus `json:"publicCopyStatus,omitempty"`
	}
	views := make([]listItem, len(items))
	for i, item := range items {
		views[i] = listItem{Skill: item, PublicCopyStatus: publicCopyStatusPtr(statuses, item.ID)}
	}
	writeJSON(w, 200, map[string]any{"items": views})
}
func (s *Server) handleSkill(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("skillID")
	switch r.Method {
	case "GET":
		value, err := s.skills.GetSkill(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		var files []skills.File
		if err = json.Unmarshal(value.Content, &files); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"skill": value, "files": files})
	case "DELETE":
		if err := s.skills.DeleteSkill(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
	}
}
func (s *Server) handleSkillTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		items, err := s.skills.ListSkillTemplates(r.Context())
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	var req skills.SkillTemplate
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || !skills.ValidName(req.Name) || req.Revision != 0 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "new template name and members required")
		return
	}
	id, err := skills.NewID("template-")
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	req.ID = id
	if req.Members == nil {
		req.Members = []string{}
	}
	value, err := s.skills.SaveSkillTemplate(r.Context(), req, 0)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 201, value)
}
func (s *Server) handleSkillTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("templateID")
	if r.Method == "DELETE" {
		if err := s.skills.DeleteSkillTemplate(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
		return
	}
	var req skills.SkillTemplate
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || !skills.ValidName(req.Name) || req.Revision < 1 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "template name, members and revision required")
		return
	}
	req.ID = id
	if req.Members == nil {
		req.Members = []string{}
	}
	value, err := s.skills.SaveSkillTemplate(r.Context(), req, req.Revision)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, value)
}
func (s *Server) handleInitialSkillsPreview(w http.ResponseWriter, r *http.Request) {
	if s.skillsApp == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	preview, err := s.skillsApp.InitialSkillsPreview(r.Context(), r.PathValue("templateID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"replace": preview.Replace, "confirmation": preview.Confirmation})
}
func (s *Server) handleContainerSkills(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "" && action != "preview" {
		s.handleNotFound(w, r)
		return
	}
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == "GET" {
		state, err := s.skills.GetContainerSkills(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"operation": skillOperationSummary(state.Operation)})
		return
	}
	if s.skillsApp == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	var req struct {
		TemplateID   string `json:"templateId"`
		Confirmation string `json:"confirmation,omitempty"`
		Reload       bool   `json:"reload"`
	}
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid skills operation")
		return
	}
	if r.PathValue("action") == "preview" {
		preview, err := s.skillsApp.SkillsPreview(r.Context(), id, req.TemplateID, req.Reload)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"replace": preview.Replace, "reload": preview.Reload, "confirmation": preview.Confirmation})
		return
	}
	operation, err := s.skillsApp.InjectSkills(r.Context(), id, req.TemplateID, req.Confirmation, req.Reload)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 202, skillOperationSummary(&operation))
}

func (s *Server) handleSkillsInventory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if _, err := s.containers.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if s.skillsApp == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	names, err := s.skillsApp.InstalledSkills(r.Context(), id)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": names})
}
