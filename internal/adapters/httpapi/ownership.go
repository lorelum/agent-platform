package httpapi

import (
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"net/http"
	"strings"
)

func (s *Server) handleConnection(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.lifecycle == nil {
		writeAPIError(w, 503, "INTERNAL", "connection information unavailable")
		return
	}
	id := r.PathValue("containerID")
	password, err := s.lifecycle.ConnectionPassword(r.Context(), id)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "container.connection.read", "container:"+id, nil)
	writeJSON(w, 200, map[string]string{"url": s.containerPaseoURL(id), "password": password})
}

func (s *Server) requireBusiness(next http.Handler) http.Handler {
	return s.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := currentAccount(r)
		management := r.Header.Get("X-AP-Context") == "management" || r.Header.Get("Authorization") != ""
		if management && !user.Admin {
			writeAPIError(w, 403, "FORBIDDEN", "administrator required")
			return
		}
		owner := user.ID
		worker := r.PathValue("containerID")
		if worker == "" && management {
			worker = r.URL.Query().Get("workerId")
		}
		if worker != "" {
			target, err := s.containers.ResourceOwner(r.Context(), "containers", worker)
			if err != nil {
				writeMappedAPIError(w, err)
				return
			}
			if !management && target != owner {
				writeAPIError(w, 404, "NOT_FOUND", "resource not found")
				return
			}
			owner = target
		} else if management && r.URL.Path == "/v1/containers" && r.Method == http.MethodGet {
			owner = r.URL.Query().Get("ownerId")
		}
		ctx := accounts.WithAccess(r.Context(), accounts.Access{ActorID: user.ID, OwnerID: owner})
		r = r.WithContext(ctx)
		resources := []struct{ prefix, param, table string }{
			{"/v1/catalog/profiles/", "profileID", "catalog_profiles"},
			{"/v1/omp-configs/", "configID", "omp_configs"},
			{"/v1/github-configs/", "configID", "github_configs"},
			{"/v1/lark-configs/", "configID", "lark_configs"},
			{"/v1/skills/", "skillID", "skills"},
			{"/v1/skill-templates/", "templateID", "skill_templates"},
			{"/v1/instructions/", "instructionID", "instructions"},
			{"/v1/mcp-sources/", "sourceID", "mcp_sources"},
			{"/v1/plugin-sources/", "sourceID", "plugin_sources"},
		}
		for _, resource := range resources {
			if !strings.HasPrefix(r.URL.Path, resource.prefix) {
				continue
			}
			id := r.PathValue(resource.param)
			if id == "" {
				continue
			}
			if resource.param == "templateID" && id == skills.WorkerOrchestrationTemplateID &&
				r.Method == http.MethodPost && r.URL.Path == resource.prefix+id+"/preview" {
				continue
			}
			target, err := s.containers.ResourceOwner(ctx, resource.table, id)
			if err != nil {
				writeMappedAPIError(w, err)
				return
			}
			if target != owner {
				writeAPIError(w, 404, "NOT_FOUND", "resource not found")
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
}
