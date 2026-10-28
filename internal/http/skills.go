package http

import (
	"encoding/json"
	"net/http"

	"github.com/lorelum/agent-platform/internal/skillhub"
	"github.com/lorelum/agent-platform/internal/storage"
)

type skillImportRequest struct {
	Files      []skillhub.File      `json:"files,omitempty"`
	Archive    []byte               `json:"archive,omitempty"`
	Format     string               `json:"format,omitempty"`
	Repository string               `json:"repository,omitempty"`
	Ref        string               `json:"ref,omitempty"`
	Selections []skillhub.Selection `json:"selections,omitempty"`
}

func (s *Server) handleSkillImport(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "preview" && action != "import" {
		s.handleNotFound(w, r)
		return
	}
	var req skillImportRequest
	if err := decodeLimitedJSON(w, r, &req, 24<<20); err != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid import (HTTP body limit 24 MiB)")
		return
	}
	source := skillhub.Source{Kind: "upload"}
	files := req.Files
	var err error
	kinds := 0
	if req.Files != nil {
		kinds++
	}
	if req.Archive != nil {
		kinds++
	}
	if req.Repository != "" {
		kinds++
	}
	if kinds != 1 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "choose exactly one directory upload, archive, or public GitHub repository")
		return
	}
	if req.Archive != nil {
		files, err = skillhub.ReadArchive(req.Archive, req.Format)
	} else if req.Repository != "" {
		files, source, err = skillhub.FetchGitHub(r.Context(), req.Repository, req.Ref)
	}
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.PathValue("action") == "import" && req.Repository != "" && req.Ref != source.Commit {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "GitHub import requires the exact identified commit")
		return
	}
	if r.PathValue("action") == "preview" {
		candidates, e := skillhub.Candidates(files)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"candidates": candidates, "source": source})
		return
	}
	if r.PathValue("action") != "import" || len(req.Selections) == 0 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "select identified skills before importing")
		return
	}
	values, err := skillhub.New(s.store).Import(r.Context(), files, source, req.Selections)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": values})
}
func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListSkills(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
func (s *Server) handleSkill(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("skillID")
	switch r.Method {
	case "GET":
		value, err := s.store.GetSkill(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		var files []skillhub.File
		if err = json.Unmarshal(value.Content, &files); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"skill": value, "files": files})
	case "PUT":
		var req struct {
			Name     string `json:"name"`
			Revision int64  `json:"revision"`
		}
		if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || !skillhub.ValidName(req.Name) || req.Revision < 1 {
			writeAPIError(w, 400, "INVALID_ARGUMENT", "name and revision required")
			return
		}
		if err := s.store.RenameSkill(r.Context(), id, req.Name, req.Revision); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
	case "DELETE":
		if err := s.store.DeleteSkill(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
	}
}
func (s *Server) handleSkillTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		items, err := s.store.ListSkillTemplates(r.Context())
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	var req storage.SkillTemplate
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || !skillhub.ValidName(req.Name) || req.Revision != 0 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "new template name and members required")
		return
	}
	id, err := skillhub.NewID("template-")
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	req.ID = id
	if req.Members == nil {
		req.Members = []string{}
	}
	value, err := s.store.SaveSkillTemplate(r.Context(), req, 0)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 201, value)
}
func (s *Server) handleSkillTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("templateID")
	if r.Method == "DELETE" {
		if err := s.store.DeleteSkillTemplate(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		w.WriteHeader(204)
		return
	}
	var req storage.SkillTemplate
	if decodeLimitedJSON(w, r, &req, maxJSONBodyBytes) != nil || !skillhub.ValidName(req.Name) || req.Revision < 1 {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "template name, members and revision required")
		return
	}
	req.ID = id
	if req.Members == nil {
		req.Members = []string{}
	}
	value, err := s.store.SaveSkillTemplate(r.Context(), req, req.Revision)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, value)
}
func (s *Server) handleInitialSkillsPreview(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, 503, "INTERNAL", "resident unavailable")
		return
	}
	preview, err := s.creator.InitialSkillsPreview(r.Context(), r.PathValue("templateID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, preview)
}
func (s *Server) handleContainerSkills(w http.ResponseWriter, r *http.Request) {
	if action := r.PathValue("action"); action != "" && action != "preview" {
		s.handleNotFound(w, r)
		return
	}
	id := r.PathValue("containerID")
	if _, err := s.store.GetContainer(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if r.Method == "GET" {
		state, err := s.store.GetContainerSkills(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		if state.Initial != nil {
			state.Initial.Package = ""
		}
		writeJSON(w, 200, state)
		return
	}
	if s.creator == nil {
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
		preview, err := s.creator.SkillsPreview(r.Context(), id, req.TemplateID, req.Reload)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, preview)
		return
	}
	operation, err := s.creator.InjectSkills(r.Context(), id, req.TemplateID, req.Confirmation, req.Reload)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 202, operation)
}
