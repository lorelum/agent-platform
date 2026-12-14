package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

const (
	maxConversationWait      = 4000 * time.Millisecond
	conversationWaitHeadroom = 2500 * time.Millisecond
)

func paseoConversationRoutes(mux *http.ServeMux, admission *usecase.PaseoAdmission) {
	const prefix = "/internal/paseo/v1/workers/{workerId}/agent-conversations"
	add := func(pattern string, operation func(*http.Request, http.ResponseWriter, *agentrun.Service, agentrun.Scope) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			readHistory := (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.PathValue("conversationId") != ""
			runs, scope, err := admission.AgentConversations(r.Context(), r.PathValue("workerId"), r.Header.Get(wire.PodHeader), readHistory)
			var body any
			if err == nil {
				body, err = operation(r, w, runs, scope)
			}
			if err != nil {
				writeConversationError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if _, ok := body.(agentrun.Receipt); ok {
				w.WriteHeader(http.StatusAccepted)
			}
			_ = json.NewEncoder(w).Encode(body)
		})
	}
	add("GET "+prefix+"/definitions", func(r *http.Request, _ http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
		query := r.URL.Query()
		scope.DefinitionFilter = query.Get("definitionId")
		if query.Has("definitionId") && (scope.DefinitionFilter == "" || len(query["definitionId"]) != 1) {
			return nil, apperr.ErrInvalid
		}
		if query.Has("includeCommands") {
			switch query.Get("includeCommands") {
			case "false":
				scope.OmitCommands = true
			case "true":
			default:
				return nil, apperr.ErrInvalid
			}
			if len(query["includeCommands"]) != 1 {
				return nil, apperr.ErrInvalid
			}
		}
		definitions, err := s.Definitions(r.Context(), scope)
		return struct {
			Definitions []agentrun.DefinitionSummary `json:"definitions"`
		}{definitions}, err
	})
	add("GET "+prefix, func(r *http.Request, _ http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
		conversations, err := s.Conversations(r.Context(), scope)
		return struct {
			Conversations []agentrun.Conversation `json:"conversations"`
		}{conversations}, err
	})
	add("GET "+prefix+"/{conversationId}", func(r *http.Request, _ http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
		delta, err := parseEventDelta(r.URL.Query())
		if err != nil {
			return nil, err
		}
		scope.EventDelta = delta
		return s.Snapshot(r.Context(), scope, r.PathValue("conversationId"))
	})
	add("GET "+prefix+"/{conversationId}/events", func(r *http.Request, _ http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, apperr.ErrInvalid
		}
		delta, err := parseEventDelta(query)
		if err != nil {
			return nil, err
		}
		wait, err := parseConversationWait(query)
		if err != nil {
			return nil, err
		}
		scope.EventDelta = delta
		after, err := strconv.ParseInt(query.Get("after"), 10, 64)
		if err != nil || len(query["after"]) != 1 {
			after = -1
		}
		var through *int64
		if query.Has("through") {
			value, err := strconv.ParseInt(query.Get("through"), 10, 64)
			if err != nil || len(query["through"]) != 1 {
				value = -1
			}
			through = &value
		}
		cid := r.PathValue("conversationId")
		if r.Method == http.MethodHead || through != nil || wait == 0 {
			return s.Events(r.Context(), scope, cid, after, through)
		}
		page, waited, err := s.WaitForEvents(r.Context(), scope, cid, after, wait, conversationWaitHeadroom)
		if err != nil || !waited {
			return page, err
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		// Read the final page first while enforcing the active account and Worker
		// generation atomically inside the same SQLite read-only transaction, then
		// re-verify the external Secret and live Pod before sending the response.
		page, err = s.Events(r.Context(), scope, cid, after, nil)
		if err != nil {
			return nil, err
		}
		_, recheckScope, err := admission.AgentConversations(r.Context(), r.PathValue("workerId"), r.Header.Get(wire.PodHeader), true)
		if err != nil {
			return nil, err
		}
		if scope.AuthGuard == nil || recheckScope.AuthGuard == nil {
			return nil, &usecase.PaseoAdmissionError{Code: usecase.PaseoTargetChanged}
		}
		if recheckScope.AuthGuard.PasswordUID != scope.AuthGuard.PasswordUID {
			return nil, &usecase.PaseoAdmissionError{Code: usecase.PaseoRevoked}
		}
		if recheckScope.Owner != scope.Owner || recheckScope.WorkerID != scope.WorkerID || recheckScope.PodUID != scope.PodUID ||
			*recheckScope.AuthGuard != *scope.AuthGuard {
			return nil, &usecase.PaseoAdmissionError{Code: usecase.PaseoTargetChanged}
		}
		return page, nil
	})
	for _, route := range []struct {
		path    string
		command bool
	}{
		{"", false},
		{"/{conversationId}/runs", false},
		{"/command-turns", true},
		{"/{conversationId}/command-turns", true},
	} {
		add("POST "+prefix+route.path, func(r *http.Request, w http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
			cid := r.PathValue("conversationId")
			var input agentrun.ConversationInput
			if cid == "" {
				if err := decodeLimitedJSON(w, r, &input, wire.MaxManifest); err != nil {
					return nil, apperr.ErrInvalid
				}
			} else {
				var followup struct {
					MessageID string `json:"messageId"`
					Input     string `json:"input"`
				}
				if err := decodeLimitedJSON(w, r, &followup, wire.MaxManifest); err != nil {
					return nil, apperr.ErrInvalid
				}
				input.MessageID, input.Input = followup.MessageID, followup.Input
			}
			if route.command {
				return s.StartCommandConversation(r.Context(), scope, cid, input)
			}
			return s.StartConversation(r.Context(), scope, cid, input)
		})
	}
	for _, route := range []struct{ path, action string }{{"steer", "steer"}, {"cancel", "cancel"}, {"permissions/{callId}", "permission"}} {
		add("POST "+prefix+"/{conversationId}/runs/{runId}/"+route.path, func(r *http.Request, w http.ResponseWriter, s *agentrun.Service, scope agentrun.Scope) (any, error) {
			var input struct {
				MessageID string `json:"messageId"`
				Input     string `json:"input"`
				Decision  string `json:"decision"`
			}
			if err := decodeLimitedJSON(w, r, &input, wire.MaxManifest); err != nil {
				return nil, apperr.ErrInvalid
			}
			err := s.Control(r.Context(), scope, r.PathValue("runId"), wire.Control{ConversationID: r.PathValue("conversationId"),
				MessageID: input.MessageID, Action: route.action, Input: input.Input, Decision: input.Decision, CallID: r.PathValue("callId")})
			return struct {
				Status string `json:"status"`
			}{"accepted"}, err
		})
	}
}

func parseEventDelta(query url.Values) (bool, error) {
	if !query.Has("delta") {
		return false, nil
	}
	if len(query["delta"]) != 1 {
		return false, apperr.ErrInvalid
	}
	switch query.Get("delta") {
	case "1":
		return true, nil
	case "0":
		return false, nil
	default:
		return false, apperr.ErrInvalid
	}
}

func parseConversationWait(query url.Values) (time.Duration, error) {
	if !query.Has("waitMs") {
		return 0, nil
	}
	raw := query.Get("waitMs")
	if len(query["waitMs"]) != 1 || raw == "" {
		return 0, apperr.ErrInvalid
	}
	ms, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, apperr.ErrInvalid
	}
	if ms == 0 {
		return 0, nil
	}
	maxMs := uint64(maxConversationWait / time.Millisecond)
	if ms > maxMs {
		ms = maxMs
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func writeConversationError(w http.ResponseWriter, err error) {
	var admission *usecase.PaseoAdmissionError
	if errors.As(err, &admission) {
		writePaseoAdmissionError(w, err)
		return
	}
	if errors.Is(err, agentrun.ErrHistoryAccountRevoked) {
		writePaseoAdmissionError(w, &usecase.PaseoAdmissionError{Code: usecase.PaseoRevoked})
		return
	}
	if errors.Is(err, agentrun.ErrHistoryTargetChanged) {
		writePaseoAdmissionError(w, &usecase.PaseoAdmissionError{Code: usecase.PaseoTargetChanged})
		return
	}
	var status int
	var code string
	switch {
	case errors.Is(err, apperr.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, apperr.ErrNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, apperr.ErrConflict), errors.Is(err, agentrun.ErrPodReplaced):
		status, code = http.StatusConflict, "conflict"
	case errors.Is(err, agentrun.ErrRunCommandsUnavailable):
		status, code = http.StatusConflict, agentrun.FailureRunCommandsUnavailable
	case errors.Is(err, agentrun.ErrPolicyOverridesUnavailable):
		status, code = http.StatusConflict, agentrun.FailurePolicyOverridesUnavailable
	case errors.Is(err, agentrun.ErrRunCommandNotSelected):
		status, code = http.StatusConflict, wire.RunCommandNotSelected
	case errors.Is(err, agentrun.ErrUnavailable):
		status, code = http.StatusServiceUnavailable, "temporarily_unavailable"
	default:
		status, code = http.StatusInternalServerError, "internal_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}
