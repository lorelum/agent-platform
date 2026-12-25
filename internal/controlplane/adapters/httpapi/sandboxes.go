package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const maxSandboxJSONBodyBytes = 64 << 10

type sandboxCallerIDKey struct{}

func (s *Server) sandboxRoutes() {
	s.mux.Handle("/v1/sandbox/capabilities", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleSandboxCapabilities)))
	s.mux.Handle("/v1/sandbox/templates", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleListSandboxTemplates)))
	s.mux.Handle("/v1/sandbox/templates/{name}", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxTemplate)))
	s.mux.Handle("/v1/sandbox/create-keys/{createKey}", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxByCreateKey)))
	s.mux.Handle("/v1/sandboxes", s.requireSandboxAuth(methodHandlers(map[string]http.HandlerFunc{
		http.MethodPost: s.handleCreateSandbox,
		http.MethodGet:  s.handleListSandboxes,
	})))
	s.mux.Handle("/v1/sandboxes/{sandboxId}", s.requireSandboxAuth(methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet:    s.handleGetSandbox,
		http.MethodDelete: s.handleDeleteSandbox,
	})))
}

// requireSandboxAuth enforces uniform 503 when Sandbox is disabled and dedicated
// Caller Bearer authentication (ignoring Cookies, management APIToken, and ExecutionToken).
func (s *Server) requireSandboxAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.sandboxes == nil || s.cfg == nil || !s.cfg.SandboxEnabled {
			writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_UNAVAILABLE", "sandbox service is not available")
			return
		}
		tok, ok := strictBearerToken(r)
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		matchedCaller := ""
		for _, caller := range s.cfg.SandboxCallers {
			for _, candidate := range caller.Tokens {
				if constantTimeEq(tok, candidate) {
					matchedCaller = caller.CallerID
				}
			}
		}
		if matchedCaller == "" {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sandboxCallerIDKey{}, matchedCaller)))
	})
}

// strictBearerToken rejects missing or duplicate Authorization headers and requires
// an exact "Bearer <token>" scheme with no embedded whitespace or control characters.
func strictBearerToken(r *http.Request) (string, bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return "", false
	}
	h := vals[0]
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)-1], "Bearer") || h[len(prefix)-1] != ' ' {
		return "", false
	}
	tok := h[len(prefix):]
	if tok == "" || strings.TrimSpace(tok) != tok || strings.ContainsAny(tok, " \t\r\n\x00") {
		return "", false
	}
	return tok, true
}

func sandboxCallerID(r *http.Request) string {
	return r.Context().Value(sandboxCallerIDKey{}).(string)
}

func (s *Server) handleSandboxCapabilities(w http.ResponseWriter, r *http.Request) {
	view, err := s.sandboxes.Capabilities(sandboxCallerID(r))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleListSandboxTemplates(w http.ResponseWriter, _ *http.Request) {
	items := s.sandboxes.ListTemplates()
	if items == nil {
		items = []sandbox.TemplateSpec{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	tmpl, err := s.sandboxes.GetTemplate(r.PathValue("name"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tmpl)
}

func (s *Server) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	keyVals := r.Header.Values("Idempotency-Key")
	if len(keyVals) != 1 || !utf8.ValidString(keyVals[0]) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "single valid Idempotency-Key header is required")
		return
	}
	createKey := keyVals[0]
	req, err := decodeSandboxCreateRequest(w, r, maxSandboxJSONBodyBytes)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid sandbox create request")
		return
	}
	view, created, err := s.sandboxes.Create(r.Context(), sandboxCallerID(r), createKey, req)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if created {
		w.Header().Set("Location", "/v1/sandboxes/"+view.ID)
		writeJSON(w, http.StatusAccepted, view)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetSandboxByCreateKey(w http.ResponseWriter, r *http.Request) {
	// Ownership/existence lookup MUST run before query parameter validation so
	// cross-caller or missing lookups always return identical 404 SANDBOX_NOT_FOUND.
	view, err := s.sandboxes.GetByCreateKey(r.Context(), sandboxCallerID(r), r.PathValue("createKey"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if r.URL.Query().Has("waitMs") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "waitMs is not supported on this endpoint")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetSandbox(w http.ResponseWriter, r *http.Request) {
	// Ownership/existence lookup MUST run before query parameter validation.
	view, err := s.sandboxes.Get(r.Context(), sandboxCallerID(r), r.PathValue("sandboxId"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if r.URL.Query().Has("waitMs") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "waitMs is not supported on this endpoint")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("waitMs") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "waitMs is not supported on this endpoint")
		return
	}
	state, ok := singleQueryParam(q, "state")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate state parameter")
		return
	}
	limitRaw, ok := singleQueryParam(q, "limit")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate limit parameter")
		return
	}
	limit := sandbox.DefaultListLimit
	if limitRaw != "" {
		parsed, err := strconv.Atoi(limitRaw)
		if err != nil || parsed < 1 || parsed > sandbox.MaxListLimit {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	cursor, ok := singleQueryParam(q, "cursor")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate cursor parameter")
		return
	}
	page, err := s.sandboxes.List(r.Context(), sandboxCallerID(r), state, limit, cursor)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleDeleteSandbox(w http.ResponseWriter, r *http.Request) {
	// Ownership/existence lookup happens atomically inside Delete -> 404 SANDBOX_NOT_FOUND first.
	view, status, err := s.sandboxes.Delete(r.Context(), sandboxCallerID(r), r.PathValue("sandboxId"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, status, view)
}

func singleQueryParam(q map[string][]string, name string) (string, bool) {
	vals, exists := q[name]
	if !exists {
		return "", true
	}
	if len(vals) != 1 {
		return "", false
	}
	return vals[0], true
}

// decodeSandboxCreateRequest strictly parses SandboxCreateRequest per OpenAPI:
// rejects invalid UTF-8 bytes (preventing silent U+FFFD replacement), case-mismatched
// or duplicate keys, null values for non-nullable fields or label entries, non-integer
// numbers, unknown fields, and trailing data.
func decodeSandboxCreateRequest(w http.ResponseWriter, r *http.Request, limit int64) (sandbox.CreateRequest, error) {
	if r.ContentLength > limit {
		return sandbox.CreateRequest{}, errors.New("request body too large")
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return sandbox.CreateRequest{}, err
	}
	if !utf8.Valid(raw) {
		return sandbox.CreateRequest{}, errors.New("request body must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return sandbox.CreateRequest{}, errors.New("request body must be a JSON object")
	}

	var req sandbox.CreateRequest
	seen := make(map[string]struct{}, 8)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return sandbox.CreateRequest{}, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return sandbox.CreateRequest{}, errors.New("expected string key")
		}
		if _, dup := seen[key]; dup {
			return sandbox.CreateRequest{}, errors.New("duplicate JSON key")
		}
		seen[key] = struct{}{}

		var fieldErr error
		switch key {
		case "template":
			req.Template, fieldErr = decodeStrictJSONString(dec)
		case "resourceProfile":
			req.ResourceProfile, fieldErr = decodeStrictJSONStringPtr(dec)
		case "network":
			req.Network, fieldErr = decodeStrictJSONStringPtr(dec)
		case "queueTimeoutSeconds":
			req.QueueTimeoutSeconds, fieldErr = decodeStrictJSONIntPtr(dec)
		case "provisioningTimeoutSeconds":
			req.ProvisioningTimeoutSeconds, fieldErr = decodeStrictJSONIntPtr(dec)
		case "idleTimeoutSeconds":
			req.IdleTimeoutSeconds, fieldErr = decodeStrictJSONIntPtr(dec)
		case "ttlSeconds":
			req.TTLSeconds, fieldErr = decodeStrictJSONIntPtr(dec)
		case "labels":
			req.Labels, fieldErr = decodeStrictJSONStringMap(dec)
		default:
			fieldErr = errors.New("unknown or mis-cased field")
		}
		if fieldErr != nil {
			return sandbox.CreateRequest{}, fieldErr
		}
	}

	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return sandbox.CreateRequest{}, errors.New("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return sandbox.CreateRequest{}, errors.New("unexpected trailing tokens")
	}
	if _, hasTemplate := seen["template"]; !hasTemplate {
		return sandbox.CreateRequest{}, errors.New("missing required template field")
	}
	return req, nil
}

func decodeStrictJSONString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected string")
	}
	return s, nil
}

func decodeStrictJSONStringPtr(dec *json.Decoder) (*string, error) {
	v, err := decodeStrictJSONString(dec)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func decodeStrictJSONIntPtr(dec *json.Decoder) (*int, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return nil, errors.New("expected integer")
	}
	s := string(num)
	if strings.ContainsAny(s, ".eE") {
		return nil, errors.New("expected integer")
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return nil, errors.New("integer out of range")
	}
	return &v, nil
}

func decodeStrictJSONStringMap(dec *json.Decoder) (map[string]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("expected object")
	}
	out := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string map key")
		}
		if _, dup := out[k]; dup {
			return nil, errors.New("duplicate label key")
		}
		v, err := decodeStrictJSONString(dec)
		if err != nil {
			return nil, err
		}
		out[k] = v
		if len(out) > sandbox.MaxLabelsCount {
			return nil, errors.New("too many labels")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("expected closing object brace")
	}
	return out, nil
}

func writeSandboxError(w http.ResponseWriter, err error) {
	var valErr *sandbox.ValidationError
	switch {
	case errors.Is(err, sandbox.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "SANDBOX_NOT_FOUND", "sandbox not found")
	case errors.As(err, &valErr):
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", valErr.Message)
	case errors.Is(err, sandbox.ErrInvalidArgument):
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid sandbox request")
	case errors.Is(err, sandbox.ErrCapabilityForbidden):
		writeAPIError(w, http.StatusForbidden, "SANDBOX_CAPABILITY_FORBIDDEN", "caller is not authorized for the requested sandbox capability")
	case errors.Is(err, sandbox.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "SANDBOX_IDEMPOTENCY_CONFLICT", "Idempotency-Key was already used with different request parameters")
	case errors.Is(err, sandbox.ErrModelCapabilityDisabled):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_MODEL_CAPABILITY_DISABLED", "sandbox model capability is not enabled")
	case errors.Is(err, sandbox.ErrQuotaExceeded):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_QUOTA_EXCEEDED", "sandbox request exceeds configured caller or global quota")
	case errors.Is(err, sandbox.ErrQueueFull):
		w.Header().Set("Retry-After", strconv.Itoa(sandbox.QueueFullRetryAfterSeconds))
		writeAPIError(w, http.StatusTooManyRequests, "SANDBOX_QUEUE_FULL", "sandbox queue is full")
	case errors.Is(err, sandbox.ErrUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_UNAVAILABLE", "sandbox service is not available")
	default:
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "internal server error")
	}
}
