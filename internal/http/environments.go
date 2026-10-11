package http

import (
	"context"
	"errors"
	"net/http"

	"github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/storage"
)

type environmentRequest struct {
	Image        string                      `json:"image"`
	Dependencies []storage.DependencyMapping `json:"dependencies"`
}

type environmentView struct {
	storage.Environment
	Admissions []storage.EnvironmentAdmission `json:"admissions"`
}

func (s *Server) handleListEnvironments(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListEnvironments(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetEnvironment(w http.ResponseWriter, r *http.Request) {
	e, err := s.store.GetEnvironment(r.Context(), r.PathValue("name"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.writeEnvironmentView(w, r, e)
}

func (s *Server) writeEnvironmentView(w http.ResponseWriter, r *http.Request, e storage.Environment) {
	admissions, err := s.store.ListEnvironmentAdmissions(r.Context(), e.Image)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, environmentView{Environment: e, Admissions: admissions})
}

func (s *Server) handleRegisterEnvironment(w http.ResponseWriter, r *http.Request) {
	if s.environments == nil {
		writeAPIError(w, 503, "ENVIRONMENT_ADMISSION_UNAVAILABLE", "environment admission is not configured")
		return
	}
	var req environmentRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid environment registration")
		return
	}
	e, err := s.environments.Register(r.Context(), storage.Environment{Name: r.PathValue("name"), Image: req.Image, Dependencies: req.Dependencies}, false)
	if err != nil {
		writeEnvironmentError(w, err)
		return
	}
	s.recordAudit(r.Context(), "environment.register", "environment:"+e.Name, map[string]any{"image": e.Image})
	s.writeEnvironmentView(w, r, e)
}

func (s *Server) handleAdmitEnvironment(w http.ResponseWriter, r *http.Request) {
	if s.environments == nil {
		writeAPIError(w, 503, "ENVIRONMENT_ADMISSION_UNAVAILABLE", "environment admission is not configured")
		return
	}
	e, err := s.environments.Register(r.Context(), storage.Environment{Name: r.PathValue("name")}, true)
	if err != nil {
		writeEnvironmentError(w, err)
		return
	}
	s.recordAudit(r.Context(), "environment.admit", "environment:"+e.Name, map[string]any{"image": e.Image})
	s.writeEnvironmentView(w, r, e)
}

func writeEnvironmentError(w http.ResponseWriter, err error) {
	var rejected *environment.AdmissionError
	if errors.As(err, &rejected) {
		status := http.StatusUnprocessableEntity
		switch rejected.Code {
		case "INVALID_ARGUMENT":
			status = 400
		case "ENVIRONMENT_ADMISSION_UNAVAILABLE":
			status = 503
		case "ENVIRONMENT_REGISTRY_UNAVAILABLE":
			status = 502
		case "ENVIRONMENT_ADMISSION_TIMEOUT":
			status = 504
		}
		// Registry errors may contain credential-bearing URLs or image-controlled text.
		writeAPIError(w, status, rejected.Code, "environment admission rejected: "+rejected.Code)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		writeAPIError(w, 504, "ENVIRONMENT_ADMISSION_TIMEOUT", "environment admission deadline exceeded")
		return
	}
	writeMappedAPIError(w, err)
}
