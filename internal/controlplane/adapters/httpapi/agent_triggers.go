package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
)

func (s *Server) agentTriggerRoutes() {
	s.mux.Handle("/v1/agent-event-rules", s.requireUser(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			v, err := s.agentRuns.EventRules(r.Context(), currentAccount(r).ID)
			writeTriggerResponse(w, http.StatusOK, v, err)
		},
		http.MethodPost: saveTriggerConfig(s, (*agentrun.Service).SaveEventRule),
	})))
	s.mux.Handle("/v1/agent-event-rules/{id}", s.requireUser(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			v, err := s.agentRuns.EventRule(r.Context(), currentAccount(r).ID, r.PathValue("id"))
			writeTriggerResponse(w, http.StatusOK, v, err)
		},
		http.MethodPut: saveTriggerConfig(s, (*agentrun.Service).SaveEventRule),
	})))
	s.mux.Handle("/v1/agent-schedules", s.requireUser(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			v, err := s.agentRuns.Schedules(r.Context(), currentAccount(r).ID)
			writeTriggerResponse(w, http.StatusOK, v, err)
		},
		http.MethodPost: saveTriggerConfig(s, (*agentrun.Service).SaveSchedule),
	})))
	s.mux.Handle("/v1/agent-schedules/{id}", s.requireUser(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet: func(w http.ResponseWriter, r *http.Request) {
			v, err := s.agentRuns.Schedule(r.Context(), currentAccount(r).ID, r.PathValue("id"))
			writeTriggerResponse(w, http.StatusOK, v, err)
		},
		http.MethodPut: saveTriggerConfig(s, (*agentrun.Service).SaveSchedule),
	})))
	s.mux.Handle("/v1/agent-triggers", s.requireUser(methodHandler(http.MethodGet, s.agentTriggerHistory)))
	s.mux.Handle("/v1/agent-webhooks/{id}", methodHandler(http.MethodPost, s.deliverAgentWebhook))
}

func saveTriggerConfig[T any](s *Server, save func(*agentrun.Service, context.Context, string, string, T) (T, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input T
		if err := decodeJSON(w, r, &input); err != nil {
			writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid trigger configuration JSON")
			return
		}
		id := r.PathValue("id")
		status := http.StatusOK
		if id == "" {
			status = http.StatusCreated
		}
		v, err := save(s.agentRuns, r.Context(), currentAccount(r).ID, id, input)
		writeTriggerResponse(w, status, v, err)
	}
}

func writeTriggerResponse[T any](w http.ResponseWriter, status int, value T, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, status, value)
}

func (s *Server) agentTriggerHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var before int64
	if q.Has("cursor") {
		var err error
		before, err = strconv.ParseInt(q.Get("cursor"), 10, 64)
		if err != nil || before <= 0 {
			writeAPIError(w, http.StatusBadRequest, "INVALID", "invalid trigger cursor")
			return
		}
	}
	v, err := s.agentRuns.TriggerHistory(r.Context(), currentAccount(r).ID, q.Get("ruleId"), q.Get("scheduleId"), before)
	writeTriggerResponse(w, http.StatusOK, v, err)
}

func (s *Server) deliverAgentWebhook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, agentrun.MaxWebhookBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "INVALID", "event body exceeds byte limit")
		} else {
			writeAPIError(w, http.StatusBadRequest, "INVALID", "could not read event body")
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	v, err := s.agentRuns.DeliverWebhook(ctx, r.PathValue("id"), r.Header.Get("X-AP-Timestamp"), r.Header.Get("X-AP-Event-ID"), r.Header.Get("X-AP-Signature"), body)
	switch {
	case errors.Is(err, agentrun.ErrWebhookSignature):
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid webhook signature")
	case errors.Is(err, agentrun.ErrUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "WEBHOOK_UNAVAILABLE", "webhook verification unavailable")
	default:
		writeTriggerResponse(w, http.StatusAccepted, v, err)
	}
}
