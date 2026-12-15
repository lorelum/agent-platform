package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

var errProfileJSON = errors.New("invalid custom agent request JSON")

// Missing fields retain the previous selection. A present field must carry
// an array or object, including an empty one to clear the selection.
type selectionField[T any] struct{ value T }

func (f *selectionField[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		return fmt.Errorf("capability selection cannot be null: %w", apperr.ErrInvalid)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(&f.value)
}

type profileContentInput struct {
	Name               string                            `json:"name"`
	Model              string                            `json:"model"`
	ThinkingLevel      agentrun.ProfileThinkingLevel     `json:"thinkingLevel"`
	SystemInstructions string                            `json:"systemInstructions"`
	NativeTools        selectionField[[]string]          `json:"nativeTools"`
	Tools              selectionField[[]string]          `json:"tools"`
	ToolPolicies       selectionField[map[string]string] `json:"toolPolicies"`
	Skills             selectionField[map[string]string] `json:"skills"`
	MCPTools           selectionField[[]wire.MCPToolRef] `json:"mcpTools"`
}

func (p profileContentInput) content() agentrun.ProfileContent {
	return agentrun.ProfileContent{
		Name: p.Name, Model: p.Model, ThinkingLevel: p.ThinkingLevel, SystemInstructions: p.SystemInstructions,
		ProfileCapabilities: agentrun.ProfileCapabilities{
			NativeTools: p.NativeTools.value, Tools: p.Tools.value, ToolPolicies: p.ToolPolicies.value,
			Skills: p.Skills.value, MCPTools: p.MCPTools.value,
		},
	}
}

func decodeProfileInput(w http.ResponseWriter, r *http.Request, dst any) error {
	if err := decodeJSON(w, r, dst); err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
			return err
		}
		return errProfileJSON
	}
	return nil
}

type profileRequest struct {
	*http.Request
	store agentrun.ProfileStore
	owner string
}

func (s *Server) customProfileRoutes() {
	const profiles = "/v1/custom-agent-profiles"
	const profile = profiles + "/{profileId}"
	const worker = "/v1/containers/{containerID}"
	const runtime = worker + "/custom-agent-runtime"
	const assignments = worker + "/custom-agent-profiles"

	handle := func(status int, call func(http.ResponseWriter, profileRequest) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			store, err := s.agentRuns.ProfileStore()
			if err != nil {
				writeAPIError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "custom agent management unavailable")
				return
			}
			value, err := call(w, profileRequest{r, store, currentAccount(r).ID})
			switch {
			case errors.Is(err, errProfileJSON):
				writeAPIError(w, http.StatusBadRequest, "INVALID", errProfileJSON.Error())
			case err != nil:
				writeMappedAPIError(w, err)
			case status == http.StatusNoContent:
				w.WriteHeader(status)
			default:
				writeJSON(w, status, value)
			}
		}
	}
	route := func(path string, methods map[string]http.HandlerFunc) {
		s.mux.Handle(path, s.requireUser(methodHandlers(methods)))
	}

	route(profiles, map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			return r.store.ListProfiles(r.Context(), r.owner, r.URL.Query().Get("source"))
		}),
		http.MethodPost: handle(http.StatusCreated, func(w http.ResponseWriter, r profileRequest) (any, error) {
			var in struct {
				profileContentInput
				ID           string `json:"id"`
				FromPresetID string `json:"fromPresetId"`
			}
			if err := decodeProfileInput(w, r.Request, &in); err != nil {
				return nil, err
			}
			return r.store.CreateProfile(r.Context(), r.owner, in.ID, in.FromPresetID, in.content())
		}),
	})
	route(profile, map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			return r.store.GetProfile(r.Context(), r.owner, r.PathValue("profileId"), 0)
		}),
		http.MethodDelete: handle(http.StatusNoContent, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			revision, err := strconv.ParseInt(r.URL.Query().Get("baseRevision"), 10, 64)
			if err != nil || revision <= 0 {
				return nil, fmt.Errorf("baseRevision must be a positive integer: %w", apperr.ErrInvalid)
			}
			return nil, r.store.DeleteProfile(r.Context(), r.owner, r.PathValue("profileId"), revision)
		}),
	})
	route(profile+"/deletion-impact", map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			return r.store.ProfileDeletionImpact(r.Context(), r.owner, r.PathValue("profileId"))
		}),
	})
	route(profile+"/versions", map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			return r.store.ProfileVersions(r.Context(), r.owner, r.PathValue("profileId"))
		}),
		http.MethodPost: handle(http.StatusCreated, func(w http.ResponseWriter, r profileRequest) (any, error) {
			var in struct {
				profileContentInput
				BaseRevision int64 `json:"baseRevision"`
			}
			if err := decodeProfileInput(w, r.Request, &in); err != nil {
				return nil, err
			}
			if in.BaseRevision < 1 {
				return nil, fmt.Errorf("expected positive base revision: %w", apperr.ErrInvalid)
			}
			return r.store.PublishProfile(r.Context(), r.owner, r.PathValue("profileId"), in.BaseRevision, in.content())
		}),
	})
	route(profile+"/versions/{revision}", map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
			revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
			if err != nil || revision <= 0 {
				return nil, fmt.Errorf("revision must be a positive integer: %w", apperr.ErrInvalid)
			}
			return r.store.GetProfile(r.Context(), r.owner, r.PathValue("profileId"), revision)
		}),
	})
	route(profile+"/adopt", map[string]http.HandlerFunc{
		http.MethodPost: handle(http.StatusOK, func(w http.ResponseWriter, r profileRequest) (any, error) {
			var in struct {
				OfficialVersion string `json:"officialVersion"`
				BaseRevision    *int64 `json:"baseRevision"`
			}
			if err := decodeJSON(w, r.Request, &in); err != nil {
				return nil, errProfileJSON
			}
			if in.BaseRevision == nil || *in.BaseRevision < 0 || in.OfficialVersion == "" {
				return nil, fmt.Errorf("expected official version and nonnegative base revision: %w", apperr.ErrInvalid)
			}
			return r.store.AdoptProfile(r.Context(), r.owner, r.PathValue("profileId"), in.OfficialVersion, *in.BaseRevision)
		}),
	})
	listAssignments := func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.ProfileAssignments(r.Context(), r.owner, r.PathValue("containerID"), r.PathValue("profileId"))
	}
	route(assignments, map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, listAssignments),
	})
	route(profile+"/workers", map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, listAssignments),
	})
	setAssignment := func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return nil, r.store.SetProfileAssignment(r.Context(), r.owner, r.PathValue("containerID"), r.PathValue("profileId"), r.Method == http.MethodPut)
	}
	route(assignments+"/{profileId}", map[string]http.HandlerFunc{
		http.MethodPut:    handle(http.StatusNoContent, setAssignment),
		http.MethodDelete: handle(http.StatusNoContent, setAssignment),
	})

	s.mux.Handle("/v1/custom-agent-runtime/catalog", s.requireUser(methodHandler(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, customruntime.Catalog())
	})))
	observeRuntime := func(includeCapabilities bool) func(http.ResponseWriter, profileRequest) (any, error) {
		return func(_ http.ResponseWriter, r profileRequest) (any, error) {
			id := r.PathValue("containerID")
			enabled, err := r.store.RuntimeEnabled(r.Context(), r.owner, id)
			if err != nil {
				return nil, err
			}
			scope := agentrun.Scope{Owner: r.owner, WorkerID: id}
			state, caps := s.agentRuns.ObserveCustomRuntime(r.Context(), scope, enabled)
			if includeCapabilities {
				return struct {
					customruntime.ResourceCatalog
					Runtime *agentrun.CustomRuntimeState `json:"runtime,omitempty"`
				}{
					ResourceCatalog: s.agentRuns.RuntimeCatalog(r.Context(), scope, state, caps),
					Runtime:         &state,
				}, nil
			}
			return state, nil
		}
	}
	route(runtime, map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, observeRuntime(false)),
	})
	route(runtime+"/capabilities", map[string]http.HandlerFunc{
		http.MethodGet: handle(http.StatusOK, observeRuntime(true)),
	})
}
