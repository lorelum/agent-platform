package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func (s *Server) sandboxCallerRoutes() {
	const base = "/v1/admin/sandbox/callers"
	register := func(path string, methods map[string]http.HandlerFunc) {
		h := methodHandlers(methods)
		s.mux.Handle(base+path, s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.Header.Get("Authorization") == "" && r.Header.Get("X-AP-Context") != "management" {
				writeAPIError(w, 403, "FORBIDDEN", "management context required")
				return
			}
			if s.sandboxes == nil || !s.cfg.SandboxEnabled {
				writeSandboxError(w, sandbox.ErrUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})))
	}
	register("", map[string]http.HandlerFunc{"GET": s.readCallers, "POST": s.writeCaller})
	register("/{callerId}", map[string]http.HandlerFunc{"GET": s.readCallers, "PATCH": s.writeCaller})
	register("/{callerId}/tokens", map[string]http.HandlerFunc{"POST": s.writeCaller})
	register("/{callerId}/tokens/{keyId}", map[string]http.HandlerFunc{"DELETE": s.writeCaller})
}

func callerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sandbox.ErrCallerConflict):
		writeAPIError(w, 409, "SANDBOX_CALLER_CONFLICT", "caller ID reserved or revision changed")
	case errors.Is(err, sandbox.ErrNotFound):
		writeAPIError(w, 404, "NOT_FOUND", "caller or key not found")
	default:
		writeSandboxError(w, err)
	}
}

func (s *Server) readCallers(w http.ResponseWriter, r *http.Request) {
	if id := r.PathValue("callerId"); id != "" {
		c, err := s.sandboxes.GetCaller(r.Context(), id)
		if err != nil {
			callerError(w, err)
			return
		}
		writeJSON(w, 200, c)
		return
	}
	items, err := s.sandboxes.ListCallers(r.Context())
	if err != nil {
		callerError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// Decode into the selected fields only. JSON null clears gateway; omitted PATCH
// fields retain their values. Reject duplicate, mis-cased and unknown keys.
func decodeCallerFields(raw []byte, fields map[string]any) (map[string]bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') || !utf8.Valid(raw) {
		return nil, sandbox.ErrInvalidArgument
	}
	seen := map[string]bool{}
	for dec.More() {
		k, err := dec.Token()
		name, ok := k.(string)
		if err != nil || !ok || seen[name] || fields[name] == nil {
			return nil, sandbox.ErrInvalidArgument
		}
		seen[name] = true
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, sandbox.ErrInvalidArgument
		}
		if name == "gateway" && string(value) != "null" {
			var g sandbox.CallerGatewayPolicy
			_, err := decodeCallerFields(value, map[string]any{"models": &g.Models, "maxRequests": &g.MaxRequests, "maxConcurrent": &g.MaxConcurrent})
			if err != nil {
				return nil, err
			}
			*fields[name].(**sandbox.CallerGatewayPolicy) = &g
		} else if (name != "gateway" && string(value) == "null") || json.Unmarshal(value, fields[name]) != nil {
			return nil, sandbox.ErrInvalidArgument
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, sandbox.ErrInvalidArgument
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, sandbox.ErrInvalidArgument
	}
	return seen, nil
}

func (s *Server) writeCaller(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("callerId")
	var c sandbox.Caller
	var issued sandbox.IssuedKey
	var revision int64
	var err error
	var action string
	if r.Method == http.MethodDelete {
		values := r.URL.Query()["revision"]
		if len(values) != 1 {
			callerError(w, sandbox.ErrInvalidArgument)
			return
		}
		revision, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			callerError(w, sandbox.ErrInvalidArgument)
			return
		}
		c, err = s.sandboxes.RevokeCallerKey(ctx, id, revision, r.PathValue("keyId"))
		action = "revoke"
	} else {
		raw, readErr := readSandboxJSONBody(w, r, maxSandboxJSONBodyBytes, smallRequestReadTimeout)
		if readErr != nil {
			callerError(w, readErr)
			return
		}
		fields := map[string]any{"revision": &revision}
		if r.Method == http.MethodPatch || id == "" {
			if id == "" {
				delete(fields, "revision")
				fields["callerId"] = &c.CallerID
			} else {
				c, err = s.sandboxes.GetCaller(ctx, id)
				if err != nil {
					callerError(w, err)
					return
				}
				fields["enabled"] = &c.Enabled
			}
			fields["maxActive"], fields["maxQueued"] = &c.MaxActive, &c.MaxQueued
			fields["allowInternet"], fields["gateway"] = &c.AllowInternet, &c.Gateway
		}
		seen, decodeErr := decodeCallerFields(raw, fields)
		if decodeErr != nil || (id == "" && (!seen["maxActive"] || !seen["maxQueued"])) || (r.Method == http.MethodPatch && len(seen) < 2) {
			callerError(w, sandbox.ErrInvalidArgument)
			return
		}
		switch {
		case id == "":
			issued, err = s.sandboxes.CreateCaller(ctx, c.CallerPolicy)
			action = "create"
		case r.Method == http.MethodPatch:
			if revision < 1 {
				callerError(w, sandbox.ErrInvalidArgument)
				return
			}
			if revision != c.Revision {
				callerError(w, sandbox.ErrCallerConflict)
				return
			}
			c, err = s.sandboxes.UpdateCaller(ctx, c.CallerPolicy, c.Enabled, revision)
			action = "update"
		default:
			issued, err = s.sandboxes.IssueCallerKey(ctx, id, revision)
			action = "issue"
		}
	}
	if err != nil {
		callerError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		c = issued.Caller
	}
	s.recordAudit(ctx, "sandbox_caller."+action, c.CallerID, map[string]any{"revision": c.Revision})
	if r.Method == http.MethodPost {
		writeJSON(w, 201, issued)
		return
	}
	writeJSON(w, 200, c)
}
