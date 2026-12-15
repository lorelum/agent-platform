package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

func (s *Server) publicResourceRoutes() {
	s.mux.Handle("/v1/public-resources", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handlePublicLibrary, "POST": s.handlePublishPublic})))
	s.mux.Handle("/v1/public-resources/{versionID}", s.requireBusiness(methodHandler("GET", s.handlePublicVersion)))
	s.mux.Handle("/v1/public-resources/{versionID}/{action}", s.requireBusiness(methodHandler("POST", s.handlePublicAction)))
	s.mux.Handle("/v1/public-copies/{kind}/{copyID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handlePublicCopy, "POST": s.handlePublicCopy})))
	s.mux.Handle("/v1/containers/{containerID}/public-resources/{versionID}/{action}", s.requireBusiness(methodHandler("POST", s.handleApplyPublic)))
}
func (s *Server) publicReady(w http.ResponseWriter) bool {
	if s.publicLibrary != nil {
		return true
	}
	writeAPIError(w, 503, "INTERNAL", "Public resource library unavailable")
	return false
}

func (s *Server) listPublicCopyStatuses(ctx context.Context, kind string, count int) (map[string]usecase.PublicCopyStatus, error) {
	if s.publicLibrary == nil || count == 0 {
		return nil, nil
	}
	return s.publicLibrary.ListPublicCopyStatuses(ctx, kind)
}

func publicCopyStatusPtr(statuses map[string]usecase.PublicCopyStatus, id string) *usecase.PublicCopyStatus {
	if statuses == nil {
		return nil
	}
	st, ok := statuses[id]
	if !ok {
		return nil
	}
	return &st
}

func decodePublicJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if err := decodeLimitedJSON(w, r, dst, limit); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid request body")
		return false
	}
	return true
}

func (s *Server) handlePublicCopy(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	actor := currentAccount(r).ID
	ctx := accounts.WithAccess(r.Context(), accounts.Access{ActorID: actor, OwnerID: actor})
	kind, id := r.PathValue("kind"), r.PathValue("copyID")
	if r.Method == http.MethodGet {
		out, err := s.publicLibrary.CheckPublicCopy(ctx, kind, id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	var req struct {
		Revision  int64       `json:"revision"`
		VersionID string      `json:"versionId"`
		Confirmed bool        `json:"confirmed"`
		Binding   mcp.Binding `json:"binding"`
	}
	if !decodePublicJSON(w, r, &req, mcpprojection.MaxBytes) {
		return
	}
	if !req.Confirmed || req.Revision < 1 || strings.TrimSpace(req.VersionID) == "" {
		writeMappedAPIError(w, apperr.ErrInvalid)
		return
	}
	var err error
	if kind != "mcp" {
		err = s.publicLibrary.UpdatePublicCopy(ctx, kind, id, req.VersionID, req.Revision)
	} else if s.mcp == nil {
		err = apperr.ErrConflict
	} else {
		var state usecase.PublicCopy
		state, err = s.publicLibrary.CheckPublicCopy(ctx, kind, id)
		switch {
		case err != nil:
		case state.Revision != req.Revision || state.Update == nil || state.Update.ID != req.VersionID:
			err = apperr.ErrConfirmationExpired
		default:
			current, getErr := s.mcp.Get(ctx, id)
			if getErr != nil {
				err = getErr
				break
			}
			source, bindErr := mcp.BindPublic(*state.Update.MCP, req.Binding)
			if bindErr != nil {
				err = bindErr
				break
			}
			source.ID, source.Revision, source.Name, source.CopyOf = id, req.Revision, current.Name, req.VersionID
			_, err = s.mcp.Save(ctx, source)
		}
	}
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
	admin := currentAccount(r)
	if !admin.Admin {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "administrator required")
		return
	}
	if !s.publicReady(w) {
		return
	}
	var in usecase.PublishResource
	if !decodePublicJSON(w, r, &in, 32<<10) {
		return
	}
	ctx := accounts.WithAccess(r.Context(), accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	v, err := s.publicLibrary.PublishResource(ctx, in)
	if errors.Is(err, usecase.ErrPublicResourceUnchanged) {
		writeAPIError(w, http.StatusConflict, "PUBLIC_RESOURCE_UNCHANGED", "内容未变化，未发布新版本")
		return
	}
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
	switch r.PathValue("action") {
	case "withdraw":
		if !currentAccount(r).Admin {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "administrator required")
			return
		}
		var req struct{}
		if !decodePublicJSON(w, r, &req, 4096) {
			return
		}
		id := r.PathValue("versionID")
		if err := s.publicLibrary.WithdrawPublicVersion(r.Context(), id); err != nil {
			writeMappedAPIError(w, err)
			return
		}
		s.recordAudit(r.Context(), "public.withdraw", "public:"+id, nil)
		w.WriteHeader(204)
	case "copy":
		var req struct {
			Name    string      `json:"name"`
			Binding mcp.Binding `json:"binding"`
		}
		if !decodePublicJSON(w, r, &req, mcpprojection.MaxBytes) {
			return
		}
		v, err := s.publicLibrary.GetPublicVersion(r.Context(), r.PathValue("versionID"))
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		// "Copy to my resources" belongs to the actor, including explicit management reads.
		r = r.WithContext(accounts.WithAccess(r.Context(), accounts.Access{ActorID: currentAccount(r).ID, OwnerID: currentAccount(r).ID}))
		if v.Withdrawn || !v.Current {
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
	default:
		writeMappedAPIError(w, apperr.ErrNotFound)
	}
}
func (s *Server) handleApplyPublic(w http.ResponseWriter, r *http.Request) {
	if !s.publicReady(w) {
		return
	}
	var req struct {
		Agent        string      `json:"agent"`
		Agents       []string    `json:"agents"`
		Reload       bool        `json:"reload"`
		Confirmation string      `json:"confirmation"`
		Binding      mcp.Binding `json:"binding"`
	}
	if !decodePublicJSON(w, r, &req, mcpprojection.MaxBytes) {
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
	if v.Withdrawn || !v.Current {
		writeMappedAPIError(w, apperr.ErrConflict)
		return
	}
	if v.Kind != "mcp" && req.Agents != nil {
		writeMappedAPIError(w, apperr.ErrInvalid)
		return
	}
	worker := r.PathValue("containerID")
	switch v.Kind {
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
		if s.mcp == nil || (req.Agent != "" && req.Agents != nil) {
			writeMappedAPIError(w, apperr.ErrInvalid)
			return
		}
		agents := req.Agents
		if req.Agent != "" {
			agents = []string{req.Agent}
		}
		if len(agents) < 1 || len(agents) > 2 {
			writeMappedAPIError(w, apperr.ErrInvalid)
			return
		}
		// Retain unrelated accepted definitions; selecting a release replaces only its own lineage.
		state, e := s.mcp.State(r.Context(), worker)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		retained := make(map[string][]string, len(agents))
		for _, agent := range agents {
			for _, source := range state.Snapshot.Agents[agent] {
				if source.ID == v.ID {
					continue
				}
				if strings.HasPrefix(source.ID, "public-") {
					old, e := s.publicLibrary.GetPublicVersion(r.Context(), source.ID)
					if e != nil {
						writeMappedAPIError(w, e)
						return
					}
					if old.ResourceID == v.ResourceID {
						continue
					}
				}
				retained[agent] = append(retained[agent], source.ID)
			}
		}
		input := mcp.Request{Agents: agents, SourceIDs: []string{v.ID}, RetainSourceIDs: retained, RetainRevision: &state.Revision, Reload: req.Reload, Confirmation: req.Confirmation, Bindings: map[string]mcp.Binding{v.ID: req.Binding}}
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
		out, e := s.plugins.Install(r.Context(), worker, v.Plugin.Agent, v.ID, v.Plugin.Plugins[0].Name, true, &facts.DesiredRevision)
		if e != nil {
			writeMappedAPIError(w, e)
			return
		}
		writeJSON(w, 200, out)
	default:
		writeMappedAPIError(w, apperr.ErrInvalid)
	}
}
