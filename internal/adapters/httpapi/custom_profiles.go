package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/customruntime"
)

var errProfileJSON = errors.New("invalid custom agent request JSON")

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

	add := func(pattern string, status int, call func(http.ResponseWriter, profileRequest) (any, error)) {
		s.mux.Handle(pattern, s.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		})))
	}
	add("GET "+profiles, http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.ListProfiles(r.Context(), r.owner, r.URL.Query().Get("source"))
	})
	add("GET "+profile, http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.GetProfile(r.Context(), r.owner, r.PathValue("profileId"), 0)
	})
	add("GET "+profile+"/deletion-impact", http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.ProfileDeletionImpact(r.Context(), r.owner, r.PathValue("profileId"))
	})
	add("DELETE "+profile, http.StatusNoContent, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		revision, err := strconv.ParseInt(r.URL.Query().Get("baseRevision"), 10, 64)
		if err != nil || revision <= 0 {
			return nil, fmt.Errorf("baseRevision must be a positive integer: %w", apperr.ErrInvalid)
		}
		return nil, r.store.DeleteProfile(r.Context(), r.owner, r.PathValue("profileId"), revision)
	})
	add("GET "+profile+"/versions", http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.ProfileVersions(r.Context(), r.owner, r.PathValue("profileId"))
	})
	add("GET "+profile+"/versions/{revision}", http.StatusOK, func(_ http.ResponseWriter, r profileRequest) (any, error) {
		revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
		if err != nil || revision <= 0 {
			return nil, fmt.Errorf("revision must be a positive integer: %w", apperr.ErrInvalid)
		}
		return r.store.GetProfile(r.Context(), r.owner, r.PathValue("profileId"), revision)
	})
	add("POST "+profiles, http.StatusCreated, func(w http.ResponseWriter, r profileRequest) (any, error) {
		var in struct {
			agentrun.ProfileContent
			ID           string `json:"id"`
			FromPresetID string `json:"fromPresetId"`
		}
		if err := decodeProfileInput(w, r.Request, &in); err != nil {
			return nil, err
		}
		return r.store.CreateProfile(r.Context(), r.owner, in.ID, in.FromPresetID, in.ProfileContent)
	})
	add("POST "+profile+"/versions", http.StatusCreated, func(w http.ResponseWriter, r profileRequest) (any, error) {
		var in struct {
			agentrun.ProfileContent
			BaseRevision int64 `json:"baseRevision"`
		}
		if err := decodeProfileInput(w, r.Request, &in); err != nil {
			return nil, err
		}
		if in.BaseRevision < 1 {
			return nil, fmt.Errorf("expected positive base revision: %w", apperr.ErrInvalid)
		}
		return r.store.PublishProfile(r.Context(), r.owner, r.PathValue("profileId"), in.BaseRevision, in.ProfileContent)
	})
	add("POST "+profile+"/adopt", http.StatusOK, func(w http.ResponseWriter, r profileRequest) (any, error) {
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
	})
	listAssignments := func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return r.store.ProfileAssignments(r.Context(), r.owner, r.PathValue("containerID"), r.PathValue("profileId"))
	}
	add("GET "+assignments, http.StatusOK, listAssignments)
	add("GET "+profile+"/workers", http.StatusOK, listAssignments)
	setAssignment := func(_ http.ResponseWriter, r profileRequest) (any, error) {
		return nil, r.store.SetProfileAssignment(r.Context(), r.owner, r.PathValue("containerID"), r.PathValue("profileId"), r.Method == http.MethodPut)
	}
	add("PUT "+assignments+"/{profileId}", http.StatusNoContent, setAssignment)
	add("DELETE "+assignments+"/{profileId}", http.StatusNoContent, setAssignment)

	s.mux.Handle("/v1/custom-agent-runtime/catalog", s.requireUser(methodHandler(http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, customruntime.Catalog())
	})))
	getRuntime := func(_ http.ResponseWriter, r profileRequest) (any, error) {
		id := r.PathValue("containerID")
		enabled, err := r.store.RuntimeEnabled(r.Context(), r.owner, id)
		if err != nil {
			return nil, err
		}
		state, caps := s.agentRuns.ObserveCustomRuntime(r.Context(), agentrun.Scope{Owner: r.owner, WorkerID: id}, enabled)
		if r.Pattern == "GET "+runtime+"/capabilities" {
			return state.Catalog(caps), nil
		}
		return state, nil
	}
	add("GET "+runtime, http.StatusOK, getRuntime)
	add("GET "+runtime+"/capabilities", http.StatusOK, getRuntime)
}
