package httpapi

import (
	"fmt"
	"net/http"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane"
)

func (s *Server) SetPublicLibrary(library controlplane.PublicLibrary) { s.publicLibrary = library }
func (s *Server) publicResourceRoutes() {
	s.mux.Handle("/v1/public-resources", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handlePublicLibrary, "POST": s.handlePublishPublic})))
	s.mux.Handle("/v1/public-resources/{versionID}", s.requireBusiness(methodHandler("GET", s.handlePublicVersion)))
	s.mux.Handle("/v1/public-resources/{versionID}/{action}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handlePublicAction, "POST": s.handlePublicAction})))
	s.mux.Handle("/v1/containers/{containerID}/public-resources", s.requireBusiness(methodHandler("GET", s.handleAcceptedPublic)))
	s.mux.Handle("/v1/containers/{containerID}/public-resources/{versionID}/{action}", s.requireBusiness(methodHandler("POST", s.handleApplyPublic)))
}
func (s *Server) publicReady(w http.ResponseWriter) bool {
	if s.publicLibrary != nil {
		return true
	}
	writeAPIError(w, 503, "INTERNAL", "Public resource library unavailable")
	return false
}
func (s *Server) handlePublicLibrary(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	items, err := s.publicLibrary.ListPublicVersions(r.Context(), r.URL.Query().Get("kind"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
func (s *Server) handlePublicVersion(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	v, err := s.publicLibrary.GetPublicVersion(r.Context(), r.PathValue("versionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *Server) handlePublishPublic(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	var in controlplane.PublishResource
	if decodeLimitedJSON(w, r, &in, 32<<10) != nil {
		return
	}
	if currentAccount(r).Admin && (r.Header.Get("X-AP-Context") == "management" || r.Header.Get("Authorization") != "") {
		table := map[string]string{"skill": "skills", "instruction": "instructions", "mcp": "mcp_sources", "plugin": "plugin_sources"}[in.Kind]
		owner, err := s.containers.ResourceOwner(r.Context(), table, in.SourceID)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		r = r.WithContext(accounts.WithAccess(r.Context(), accounts.Access{ActorID: currentAccount(r).ID, OwnerID: owner}))
	}
	v, err := s.publicLibrary.PublishResource(r.Context(), in)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "public.publish", "public:"+v.ID, map[string]any{"sourceId": v.SourceID, "sourceRevision": v.SourceRevision})
	writeJSON(w, 201, v)
}
func (s *Server) handlePublicAction(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	v, err := s.publicLibrary.GetPublicVersion(r.Context(), r.PathValue("versionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	action := r.PathValue("action")
	if action == "updates" && r.Method == http.MethodGet {
		versions, err := s.publicLibrary.ListPublicVersions(r.Context(), v.Kind)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		items := []controlplane.PublicVersion{}
		for _, candidate := range versions {
			if candidate.ResourceID == v.ResourceID && candidate.Version > v.Version && !candidate.Withdrawn {
				items = append(items, candidate)
			}
		}
		writeJSON(w, 200, map[string]any{"items": items})
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, 405, "METHOD_NOT_ALLOWED", "POST required")
		return
	}
	switch action {
	case "withdraw":
		var req struct {
			All bool `json:"all"`
		}
		if decodeLimitedJSON(w, r, &req, 4096) != nil {
			return
		}
		if currentAccount(r).Admin && (r.Header.Get("X-AP-Context") == "management" || r.Header.Get("Authorization") != "") {
			r = r.WithContext(accounts.WithAccess(r.Context(), accounts.Access{ActorID: currentAccount(r).ID, OwnerID: v.AuthorID}))
		}
		if err := s.publicLibrary.WithdrawPublicVersion(r.Context(), v.ID, req.All); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		s.recordAudit(r.Context(), "public.withdraw", "public:"+v.ID, map[string]any{"all": req.All})
		w.WriteHeader(204)
	case "copy":
		var req struct {
			Name    string      `json:"name"`
			Binding mcp.Binding `json:"binding"`
		}
		if decodeLimitedJSON(w, r, &req, mcp.MaxBytes) != nil {
			return
		}
		// "Copy to my resources" belongs to the actor, including explicit management reads.
		r = r.WithContext(accounts.WithAccess(r.Context(), accounts.Access{ActorID: currentAccount(r).ID, OwnerID: currentAccount(r).ID}))
		if v.Withdrawn {
			writeMappedAPIError(w, apperr.ErrConflict)
			return
		}
		var id string
		if v.Kind == "mcp" {
			if s.mcp == nil {
				writeMappedAPIError(w, apperr.ErrConflict)
				return
			}
			source, bindErr := mcp.BindPublic(*v.MCP, req.Binding)
			if bindErr != nil {
				writeMappedAPIError(w, bindErr)
				return
			}
			source.ID, source.Revision, source.Name, source.CopyOf = "", 0, req.Name, v.ID
			saved, saveErr := s.mcp.Save(r.Context(), source)
			err = saveErr
			id = saved.ID
		} else {
			id, err = s.publicLibrary.CopyPublicVersion(r.Context(), v.ID, req.Name)
		}
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 201, map[string]string{"id": id, "kind": v.Kind})
	case "initial-preview":
		if v.Withdrawn {
			writeMappedAPIError(w, apperr.ErrConflict)
			return
		}
		switch v.Kind {
		case "skill":
			if s.skillsApp == nil {
				writeMappedAPIError(w, apperr.ErrConflict)
				return
			}
			p, e := s.skillsApp.InitialSkillsPreview(r.Context(), v.ID)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 200, p)
		case "instruction":
			if s.instructionsApp == nil {
				writeMappedAPIError(w, apperr.ErrConflict)
				return
			}
			p, e := s.instructionsApp.InitialInstructionPreview(r.Context(), v.ID)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 200, p)
		default:
			writeMappedAPIError(w, apperr.ErrInvalid)
		}
	default:
		writeMappedAPIError(w, apperr.ErrNotFound)
	}
}
func (s *Server) handleAcceptedPublic(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	items, err := s.publicLibrary.AcceptedPublicResources(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}
func (s *Server) handleApplyPublic(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	var req struct {
		Agent        string      `json:"agent"`
		Reload       bool        `json:"reload"`
		Confirmation string      `json:"confirmation"`
		Binding      mcp.Binding `json:"binding"`
	}
	if decodeLimitedJSON(w, r, &req, mcp.MaxBytes) != nil {
		return
	}
	action := r.PathValue("action")
	if action != "preview" && action != "apply" {
		writeMappedAPIError(w, apperr.ErrNotFound)
		return
	}
	v, err := s.publicLibrary.GetPublicVersion(r.Context(), r.PathValue("versionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if v.Withdrawn {
		writeMappedAPIError(w, apperr.ErrConflict)
		return
	}
	worker := r.PathValue("containerID")
	switch v.Kind {
	case "skill":
		if s.skillsApp == nil {
			writeMappedAPIError(w, apperr.ErrConflict)
			return
		}
		if action == "preview" {
			out, e := s.skillsApp.SkillsPreview(r.Context(), worker, v.ID, req.Reload)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 200, out)
		} else {
			out, e := s.skillsApp.InjectSkills(r.Context(), worker, v.ID, req.Confirmation, req.Reload)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 202, skillOperationSummary(&out))
		}
	case "instruction":
		if s.instructionsApp == nil {
			writeMappedAPIError(w, apperr.ErrConflict)
			return
		}
		input := instructions.InstructionRequest{Agent: v.Instruction.Agent, ConfigID: v.ID, Reload: req.Reload, Confirmation: req.Confirmation}
		if action == "preview" {
			out, e := s.instructionsApp.InstructionPreview(r.Context(), worker, input)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 200, out)
		} else {
			out, e := s.instructionsApp.ApplyInstruction(r.Context(), worker, input)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 202, instructionOperationSummary(out))
		}
	case "mcp":
		if s.mcp == nil || (req.Agent != "codex" && req.Agent != "omp") {
			writeMappedAPIError(w, apperr.ErrInvalid)
			return
		}
		// Retain unrelated accepted definitions; selecting a release replaces only its own lineage.
		state, e := s.mcp.State(r.Context(), worker)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		ids := []string{}
		for _, source := range state.Snapshot.Agents[req.Agent] {
			if source.ID == v.ID {
				continue
			}
			if len(source.ID) > 7 && source.ID[:7] == "public-" {
				old, e := s.publicLibrary.GetPublicVersion(r.Context(), source.ID)
				if e != nil {
					writeMappedAPIError(w, e)
					return
				}
				if old.ResourceID == v.ResourceID {
					continue
				}
			}
			ids = append(ids, source.ID)
		}
		input := mcp.Request{Agents: []string{req.Agent}, SourceIDs: append(ids, v.ID), Reload: req.Reload, Confirmation: req.Confirmation, Bindings: map[string]mcp.Binding{v.ID: req.Binding}}
		if action == "preview" {
			out, e := s.mcp.Preview(r.Context(), worker, input)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 200, out)
		} else {
			out, e := s.mcp.Apply(r.Context(), worker, input)
			if e != nil {
				writeMappedAPIError(w, e)
				return
			}
			writeJSON(w, 202, out)
		}
	case "plugin":
		if s.plugins == nil || len(v.Plugin.Plugins) != 1 {
			writeMappedAPIError(w, apperr.ErrConflict)
			return
		}
		// The definition ID and worker runtime revision are the explicit confirmation target.
		facts, e := s.containers.GetContainer(r.Context(), worker)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		confirmation := fmt.Sprintf("%s:%s:%d", v.ID, worker, facts.DesiredRevision)
		if action == "preview" {
			writeJSON(w, 200, map[string]any{"confirmation": confirmation, "source": v.Plugin, "effect": "new-session", "warning": "Third-party code; mutable external source; installed version is observed separately"})
			return
		}
		if req.Confirmation != confirmation {
			writeMappedAPIError(w, apperr.ErrConfirmationExpired)
			return
		}
		out, e := s.plugins.Install(r.Context(), worker, v.Plugin.Agent, v.ID, v.Plugin.Plugins[0].Name, true)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		writeJSON(w, 200, out)
	default:
		writeMappedAPIError(w, apperr.ErrInvalid)
	}
}
