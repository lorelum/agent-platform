package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func (s *Server) registerSandboxAdminRoute(path string, methods map[string]http.HandlerFunc) {
	h := methodHandlers(methods)
	s.mux.Handle(path, s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Authorization") == "" && r.Header.Get("X-AP-Context") != "management" {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "management context required")
			return
		}
		if s.sandboxes == nil || s.cfg == nil || !s.cfg.SandboxEnabled {
			writeSandboxError(w, sandbox.ErrUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})))
}

func (s *Server) sandboxAssetRoutes() {
	s.registerSandboxAdminRoute("/v1/admin/sandbox/templates", map[string]http.HandlerFunc{
		http.MethodGet:  s.handleAdminListSandboxTemplates,
		http.MethodPost: s.handleAdminCreateSandboxTemplate,
	})
	s.registerSandboxAdminRoute("/v1/admin/sandbox/templates/{name}", map[string]http.HandlerFunc{
		http.MethodGet:   s.handleAdminGetSandboxTemplate,
		http.MethodPatch: s.handleAdminPatchSandboxTemplate,
	})
	s.registerSandboxAdminRoute("/v1/admin/sandbox/daemon", map[string]http.HandlerFunc{
		http.MethodGet: s.handleAdminGetSandboxDaemon,
		http.MethodPut: s.handleAdminPutSandboxDaemon,
	})
}

func writeSandboxAssetError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sandbox.ErrAssetConflict):
		writeAPIError(w, http.StatusConflict, "CONFLICT", "sandbox asset name or revision conflict")
	case errors.Is(err, sandbox.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "sandbox template not found")
	default:
		writeSandboxError(w, err)
	}
}

func (s *Server) handleAdminListSandboxTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := s.sandboxes.ListManagedTemplates(r.Context())
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	if items == nil {
		items = []sandbox.ManagedTemplate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleAdminGetSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	tmpl, err := s.sandboxes.GetManagedTemplate(r.Context(), r.PathValue("name"))
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tmpl)
}

func (s *Server) handleAdminCreateSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	raw, err := readSandboxJSONBody(w, r, maxSandboxJSONBodyBytes, smallRequestReadTimeout)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	tmpl, err := decodeManagedTemplateCreate(raw)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	created, err := s.sandboxes.CreateManagedTemplate(r.Context(), tmpl)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	s.recordAudit(r.Context(), "sandbox_template.create", created.Name, map[string]any{
		"revision": created.Revision,
		"enabled":  created.Enabled,
	})
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleAdminPatchSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	raw, err := readSandboxJSONBody(w, r, maxSandboxJSONBodyBytes, smallRequestReadTimeout)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	patch, err := decodeManagedTemplatePatch(raw)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	updated, err := s.sandboxes.UpdateManagedTemplate(r.Context(), r.PathValue("name"), patch)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	s.recordAudit(r.Context(), "sandbox_template.update", updated.Name, map[string]any{
		"revision": updated.Revision,
		"enabled":  updated.Enabled,
	})
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleAdminGetSandboxDaemon(w http.ResponseWriter, r *http.Request) {
	daemon, err := s.sandboxes.GetDaemon(r.Context())
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, daemon)
}

func (s *Server) handleAdminPutSandboxDaemon(w http.ResponseWriter, r *http.Request) {
	raw, err := readSandboxJSONBody(w, r, maxSandboxJSONBodyBytes, smallRequestReadTimeout)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	imageDigest, revision, err := decodeManagedDaemonPut(raw)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	daemon, err := s.sandboxes.PutDaemon(r.Context(), imageDigest, revision)
	if err != nil {
		writeSandboxAssetError(w, err)
		return
	}
	s.recordAudit(r.Context(), "sandbox_daemon.update", "daemon", map[string]any{
		"revision": daemon.Revision,
	})
	writeJSON(w, http.StatusOK, daemon)
}

func decodeStrictJSONInt64(dec *json.Decoder) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errors.New("expected integer")
	}
	s := string(num)
	if strings.ContainsAny(s, ".eE") {
		return 0, errors.New("expected integer")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.New("integer out of range")
	}
	return v, nil
}

func decodeStrictJSONObject(raw []byte, visit func(key string, dec *json.Decoder) error) (map[string]bool, error) {
	if !utf8.Valid(raw) {
		return nil, sandbox.ErrInvalidArgument
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return nil, sandbox.ErrInvalidArgument
	}
	seen := make(map[string]bool)
	for dec.More() {
		k, err := dec.Token()
		key, ok := k.(string)
		if err != nil || !ok || seen[key] {
			return nil, sandbox.ErrInvalidArgument
		}
		seen[key] = true
		if err := visit(key, dec); err != nil {
			return nil, sandbox.ErrInvalidArgument
		}
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return nil, sandbox.ErrInvalidArgument
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, sandbox.ErrInvalidArgument
	}
	return seen, nil
}

func decodeManagedTemplateCreate(raw []byte) (sandbox.ManagedTemplate, error) {
	tmpl := sandbox.ManagedTemplate{
		Platform:        sandbox.PlatformLinuxAMD64,
		DefaultWorkdir:  sandbox.DefaultWorkdir,
		DefaultNetwork:  sandbox.NetworkNone,
		ResourceProfile: sandbox.ResourceProfileStandard,
		DefaultEnv:      map[string]string{},
		Enabled:         true,
	}
	seen, err := decodeStrictJSONObject(raw, func(key string, dec *json.Decoder) error {
		switch key {
		case "name":
			v, err := decodeStrictJSONString(dec)
			tmpl.Name = v
			return err
		case "platform":
			v, err := decodeStrictJSONString(dec)
			tmpl.Platform = v
			return err
		case "imageDigest":
			v, err := decodeStrictJSONString(dec)
			tmpl.ImageDigest = v
			return err
		case "uid":
			v, err := decodeStrictJSONInt64(dec)
			tmpl.UID = v
			return err
		case "gid":
			v, err := decodeStrictJSONInt64(dec)
			tmpl.GID = v
			return err
		case "defaultWorkdir":
			v, err := decodeStrictJSONString(dec)
			tmpl.DefaultWorkdir = v
			return err
		case "defaultNetwork":
			v, err := decodeStrictJSONString(dec)
			tmpl.DefaultNetwork = v
			return err
		case "resourceProfile":
			v, err := decodeStrictJSONString(dec)
			tmpl.ResourceProfile = v
			return err
		case "defaultEnv":
			v, err := decodeStrictJSONStringMapBounded(dec, daemonv1.ExecMaxEnvCount)
			tmpl.DefaultEnv = v
			return err
		case "enabled":
			v, err := decodeStrictJSONBoolPtr(dec)
			if err != nil {
				return err
			}
			tmpl.Enabled = *v
			return nil
		default:
			return errors.New("unknown field")
		}
	})
	if err != nil || !seen["name"] || !seen["imageDigest"] || !seen["uid"] || !seen["gid"] {
		return sandbox.ManagedTemplate{}, sandbox.ErrInvalidArgument
	}
	return tmpl, nil
}

func decodeManagedTemplatePatch(raw []byte) (sandbox.TemplatePatch, error) {
	var patch sandbox.TemplatePatch
	seen, err := decodeStrictJSONObject(raw, func(key string, dec *json.Decoder) error {
		switch key {
		case "revision":
			v, err := decodeStrictJSONInt64(dec)
			patch.Revision = v
			return err
		case "platform":
			v, err := decodeStrictJSONStringPtr(dec)
			patch.Platform = v
			return err
		case "imageDigest":
			v, err := decodeStrictJSONStringPtr(dec)
			patch.ImageDigest = v
			return err
		case "uid":
			v, err := decodeStrictJSONInt64(dec)
			if err != nil {
				return err
			}
			patch.UID = &v
			return nil
		case "gid":
			v, err := decodeStrictJSONInt64(dec)
			if err != nil {
				return err
			}
			patch.GID = &v
			return nil
		case "defaultWorkdir":
			v, err := decodeStrictJSONStringPtr(dec)
			patch.DefaultWorkdir = v
			return err
		case "defaultNetwork":
			v, err := decodeStrictJSONStringPtr(dec)
			patch.DefaultNetwork = v
			return err
		case "resourceProfile":
			v, err := decodeStrictJSONStringPtr(dec)
			patch.ResourceProfile = v
			return err
		case "defaultEnv":
			v, err := decodeStrictJSONStringMapBounded(dec, daemonv1.ExecMaxEnvCount)
			if err != nil {
				return err
			}
			patch.DefaultEnv = &v
			return nil
		case "enabled":
			v, err := decodeStrictJSONBoolPtr(dec)
			patch.Enabled = v
			return err
		default:
			return errors.New("unknown field")
		}
	})
	if err != nil || !seen["revision"] || patch.Revision < 1 || !patch.HasChanges() {
		return sandbox.TemplatePatch{}, sandbox.ErrInvalidArgument
	}
	return patch, nil
}

func decodeManagedDaemonPut(raw []byte) (string, int64, error) {
	var imageDigest string
	var revision int64
	seen, err := decodeStrictJSONObject(raw, func(key string, dec *json.Decoder) error {
		switch key {
		case "imageDigest":
			v, err := decodeStrictJSONString(dec)
			imageDigest = v
			return err
		case "revision":
			v, err := decodeStrictJSONInt64(dec)
			revision = v
			return err
		default:
			return errors.New("unknown field")
		}
	})
	if err != nil || !seen["imageDigest"] || !seen["revision"] || revision < 0 {
		return "", 0, sandbox.ErrInvalidArgument
	}
	return imageDigest, revision, nil
}
