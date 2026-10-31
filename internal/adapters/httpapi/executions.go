package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/execution"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/execution/service"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
)

const (
	maxExecutionRequestPartBytes = 1 << 20
	maxIdempotencyKeyBytes       = 128
)

func (s *Server) SetExecutionService(svc *service.Service) { s.executions = svc }

// requireExecutions 在执行服务未装配时拒绝（配置了执行凭据才会装配）。
func (s *Server) requireExecutions(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.executions == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "EXECUTION_UNAVAILABLE", "execution service is not available")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type callerIDKey struct{}

// requireExecutionAuth 只接受执行凭据；管理凭据在这里同样是无效凭据。
// 调用方 ID 来自配置里绑定该凭据的固定值，不取自 token 值或其 hash。
func (s *Server) requireExecutionAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg == nil || s.cfg.ExecutionToken == "" {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "execution API is not configured")
			return
		}
		if !constantTimeEq(bearerToken(r), s.cfg.ExecutionToken) {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerIDKey{}, s.cfg.ExecutionCallerID)))
	})
}

func callerID(r *http.Request) string { return r.Context().Value(callerIDKey{}).(string) }

type executionView struct {
	Call        execution.ExecutionCall `json:"call"`
	ID          string                  `json:"id"`
	State       string                  `json:"state"`
	Environment struct {
		Name         string                      `json:"name"`
		Image        string                      `json:"image"`
		RuntimeImage string                      `json:"runtimeImage"`
		CPImage      string                      `json:"cpImage"`
		Dependencies []taskenv.DependencyMapping `json:"dependencies"`
	} `json:"environment"`
	Protocols []string `json:"protocols"`
	Models    []string `json:"models"`
	Limits    struct {
		MaxRequests   int `json:"maxRequests"`
		MaxConcurrent int `json:"maxConcurrent"`
	} `json:"limits"`
	Input struct {
		SHA256 string `json:"sha256"`
		Bytes  int64  `json:"bytes"`
	} `json:"input"`
	CancelRequestedAt string                   `json:"cancelRequestedAt,omitempty"`
	CreatedAt         string                   `json:"createdAt"`
	Termination       *execution.Termination   `json:"termination,omitempty"`
	Artifact          execution.ArtifactStatus `json:"artifact"`
}

func viewOf(e execution.Execution) executionView {
	v := executionView{Call: e.Call, ID: e.ID, State: e.State, Protocols: e.Protocols, Models: e.Models, CreatedAt: e.CreatedAt, CancelRequestedAt: e.CancelRequestedAt, Termination: e.Termination, Artifact: e.Artifact}
	v.Environment.Name, v.Environment.Image, v.Environment.RuntimeImage = e.EnvironmentName, e.EnvironmentImage, e.RuntimeImage
	v.Environment.CPImage, v.Environment.Dependencies = e.CPImage, e.Dependencies
	v.Limits.MaxRequests, v.Limits.MaxConcurrent = e.MaxRequests, e.MaxConcurrent
	v.Input.SHA256, v.Input.Bytes = e.InputSHA256, e.InputBytes
	return v
}

func (s *Server) handleStartExecution(w http.ResponseWriter, r *http.Request) {
	if s.executions == nil || !s.executions.OrchestrationReady() {
		writeAPIError(w, http.StatusServiceUnavailable, "EXECUTION_UNAVAILABLE", "execution orchestration is not available")
		return
	}
	s.startExecution(w, r)
}

// startExecution 是启动操作本体：multipart，先 request（JSON）后 input（tar.gz）。
func (s *Server) startExecution(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > maxIdempotencyKeyBytes || strings.ContainsAny(key, "\r\n") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid Idempotency-Key")
		return
	}
	inputLimit := service.InputArchiveLimit()
	r.Body = http.MaxBytesReader(w, r.Body, inputLimit+2*maxExecutionRequestPartBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "multipart/form-data body is required")
		return
	}
	var req service.Request
	if !readPart(w, mr, "request", maxExecutionRequestPartBytes, func(b []byte) bool {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		// 必须恰好一个 JSON 值直到 EOF：多余的 '}' 或尾随垃圾都拒绝。
		return dec.Decode(&req) == nil && dec.Decode(&struct{}{}) == io.EOF
	}) {
		return
	}
	var tgz []byte
	if !readPart(w, mr, "input", inputLimit, func(b []byte) bool { tgz = b; return true }) {
		return
	}
	if _, err := mr.NextPart(); err != io.EOF {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unexpected extra multipart parts")
		return
	}
	e, created, err := s.executions.Accept(r.Context(), callerID(r), key, req, tgz)
	if err != nil {
		writeExecutionError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	w.Header().Set("Location", "/v1/executions/"+e.ID)
	writeJSON(w, status, viewOf(e))
}

// readPart 读取下一个 multipart 部分：名称须匹配 want，内容超过 limit 字节显式拒绝（不截断）。
func readPart(w http.ResponseWriter, mr *multipart.Reader, want string, limit int64, use func([]byte) bool) bool {
	part, err := mr.NextPart()
	if err != nil || part.FormName() != want {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "multipart parts must be request then input")
		return false
	}
	b, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err == nil && int64(len(b)) > limit {
		writeAPIError(w, http.StatusRequestEntityTooLarge, service.CodeInputTooLarge, want+" part exceeds "+strconv.FormatInt(limit, 10)+" bytes")
		return false
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeAPIError(w, http.StatusRequestEntityTooLarge, service.CodeInputTooLarge, "request body too large")
		return false
	case err != nil || !use(b):
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid "+want+" part")
		return false
	}
	return true
}

func (s *Server) handleGetExecution(w http.ResponseWriter, r *http.Request) {
	e, err := s.executions.Get(r.Context(), callerID(r), r.PathValue("id"))
	if err != nil {
		writeExecutionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(e))
}

func (s *Server) handleCancelExecution(w http.ResponseWriter, r *http.Request) {
	e, err := s.executions.Cancel(r.Context(), callerID(r), r.PathValue("id"))
	if err != nil {
		writeExecutionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(e))
}

func (s *Server) handleRetrieveArtifact(w http.ResponseWriter, r *http.Request) {
	f, e, err := s.executions.OpenArtifact(r.Context(), callerID(r), r.PathValue("id"))
	if err != nil {
		writeExecutionError(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("X-Artifact-SHA256", e.Artifact.SHA256)
	w.Header().Set("Content-Length", strconv.FormatInt(e.Artifact.Bytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func writeExecutionError(w http.ResponseWriter, err error) {
	var rejected *service.RejectError
	switch {
	case errors.As(err, &rejected):
		status := http.StatusUnprocessableEntity
		switch rejected.Code {
		case service.CodeArtifactNotReady, service.CodeArtifactUnavailable:
			status = http.StatusConflict
		case service.CodeArtifactExpired:
			status = http.StatusGone
		}
		writeAPIError(w, status, rejected.Code, rejected.Msg)
	case errors.Is(err, execution.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "EXECUTION_IDEMPOTENCY_CONFLICT", "Idempotency-Key was used with a different request")
	case errors.Is(err, execution.ErrConcurrencyFull):
		writeAPIError(w, http.StatusTooManyRequests, "EXECUTION_CONCURRENCY_FULL", "too many active executions")
	case errors.Is(err, execution.ErrStorageFull):
		writeAPIError(w, http.StatusTooManyRequests, "EXECUTION_STORAGE_FULL", "execution storage capacity exceeded")
	default:
		writeEnvironmentError(w, err)
	}
}
