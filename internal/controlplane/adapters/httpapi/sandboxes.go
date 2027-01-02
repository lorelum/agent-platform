package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const (
	maxSandboxJSONBodyBytes = 64 << 10
	smallRequestReadTimeout = 10 * time.Second
	execRequestReadTimeout  = 15 * time.Second
	execLogWriteTimeout     = 15 * time.Second
)

type sandboxCallerIDKey struct{}

func (s *Server) sandboxRoutes() {
	s.sandboxCallerRoutes()
	s.sandboxAssetRoutes()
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
	s.mux.Handle("/v1/sandboxes/{sandboxId}/uploads", s.requireSandboxAuth(methodHandler(http.MethodPost, s.handleUploadSandbox)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/upload-keys/{uploadKey}", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxUploadByKey)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/exports", s.requireSandboxAuth(methodHandler(http.MethodPost, s.handleExportSandbox)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/files", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleSandboxFile)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/execs", s.requireSandboxAuth(methodHandlers(map[string]http.HandlerFunc{
		http.MethodPost: s.handleCreateSandboxExec,
		http.MethodGet:  s.handleListSandboxExecs,
	})))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/execs/{execId}", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxExec)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/exec-keys/{opKey}", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxExecByKey)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/execs/{execId}/kill", s.requireSandboxAuth(methodHandler(http.MethodPost, s.handleKillSandboxExec)))
	s.mux.Handle("/v1/sandboxes/{sandboxId}/execs/{execId}/logs", s.requireSandboxAuth(methodHandler(http.MethodGet, s.handleGetSandboxExecLogs)))
}

// requireSandboxAuth enforces uniform 503 when Sandbox is disabled and dedicated
// Caller Bearer authentication (ignoring cookies and management credentials).
func (s *Server) requireSandboxAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.sandboxes == nil || s.cfg == nil || !s.cfg.SandboxEnabled {
			abortUnreadRequestBody(w, r)
			writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_UNAVAILABLE", "sandbox service is not available")
			return
		}
		tok, ok := strictBearerToken(r)
		if !ok {
			abortUnreadRequestBody(w, r)
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		matchedCaller, err := s.sandboxes.AuthenticateCaller(r.Context(), tok)
		if err != nil {
			abortUnreadRequestBody(w, r)
			writeSandboxError(w, sandbox.ErrUnavailable)
			return
		}
		if matchedCaller == "" {
			abortUnreadRequestBody(w, r)
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sandboxCallerIDKey{}, matchedCaller)))
	})
}

// abortUnreadRequestBody prevents net/http finishRequest from blocking indefinitely
// while draining an unread HTTP/1.1 request body (small Content-Length or chunked)
// on early rejection responses, while keeping keep-alive reuse for known-empty bodies.
func abortUnreadRequestBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Unix(1, 0))
	_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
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
	view, err := s.sandboxes.Capabilities(r.Context(), sandboxCallerID(r))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleListSandboxTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := s.sandboxes.ListTemplates(r.Context())
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if items == nil {
		items = []sandbox.TemplateSpec{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetSandboxTemplate(w http.ResponseWriter, r *http.Request) {
	tmpl, err := s.sandboxes.GetTemplate(r.Context(), r.PathValue("name"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tmpl)
}

func (s *Server) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	keyVals := r.Header.Values("Idempotency-Key")
	if len(keyVals) != 1 || !utf8.ValidString(keyVals[0]) {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "single valid Idempotency-Key header is required")
		return
	}
	createKey := keyVals[0]
	req, err := decodeSandboxCreateRequest(w, r, maxSandboxJSONBodyBytes)
	if err != nil {
		// Create treats oversized JSON as INVALID_ARGUMENT (400), not upload-style 413.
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

func sandboxPageQuery(raw string, allowFilters bool) (sandbox.ListFilter, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return sandbox.ListFilter{}, sandbox.ErrInvalidArgument
	}
	f := sandbox.ListFilter{Limit: sandbox.DefaultListLimit}
	for name, values := range q {
		if name == "label" && allowFilters {
			if len(values) > sandbox.MaxLabelsCount {
				return f, sandbox.ErrInvalidArgument
			}
			f.Labels = make(map[string]string, len(values))
			for _, pair := range values {
				key, value, found := strings.Cut(pair, ":")
				if _, duplicate := f.Labels[key]; !found || duplicate {
					return f, sandbox.ErrInvalidArgument
				}
				f.Labels[key] = value
			}
			continue
		}
		if len(values) != 1 || (!allowFilters && values[0] == "") {
			return f, sandbox.ErrInvalidArgument
		}
		switch name {
		case "limit":
			// The existing Sandbox list treats empty optional parameters as omitted.
			if values[0] == "" {
				continue
			}
			f.Limit, err = strconv.Atoi(values[0])
			if err != nil || f.Limit < 1 || f.Limit > sandbox.MaxListLimit {
				return f, sandbox.ErrInvalidArgument
			}
		case "cursor":
			f.Cursor = values[0]
		case "state":
			if !allowFilters {
				return f, sandbox.ErrInvalidArgument
			}
			f.State = values[0]
		default:
			return f, sandbox.ErrInvalidArgument
		}
	}
	return f, nil
}

func (s *Server) handleListSandboxExecs(w http.ResponseWriter, r *http.Request) {
	caller, id := sandboxCallerID(r), r.PathValue("sandboxId")
	f, err := sandboxPageQuery(r.URL.RawQuery, false)
	if err != nil {
		if ownershipErr := s.sandboxes.VerifySandboxOwnership(r.Context(), caller, id); ownershipErr != nil {
			err = ownershipErr
		}
		writeSandboxError(w, err)
		return
	}
	page, err := s.sandboxes.ListExecs(r.Context(), caller, id, f.Limit, f.Cursor)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	f, err := sandboxPageQuery(r.URL.RawQuery, true)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	f.CallerID = sandboxCallerID(r)
	page, err := s.sandboxes.List(r.Context(), f)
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

func singleHeader(h http.Header, name string) (string, bool) {
	vals := h.Values(name)
	if len(vals) != 1 || !utf8.ValidString(vals[0]) {
		return "", false
	}
	return vals[0], true
}

func (s *Server) handleUploadSandbox(w http.ResponseWriter, r *http.Request) {
	status, payload, err, bodyEOF, bodyAborted := s.executeUploadSandbox(w, r)
	rc := http.NewResponseController(w)
	if (!bodyEOF && r.ContentLength != 0) || bodyAborted {
		// Prevent net/http finishRequest from blocking while draining an unread HTTP/1.1
		// request body (or reusing a connection whose read deadline was aborted).
		w.Header().Set("Connection", "close")
		_ = rc.SetReadDeadline(time.Unix(1, 0))
	} else {
		_ = rc.SetReadDeadline(time.Time{})
	}
	_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, status, payload)
}

func (s *Server) executeUploadSandbox(w http.ResponseWriter, r *http.Request) (status int, payload any, err error, bodyEOF bool, bodyAborted bool) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")

	// Ownership/existence check MUST run first so cross-caller or missing sandbox
	// always returns identical 404 SANDBOX_NOT_FOUND prior to header/content/state checks.
	if err := s.sandboxes.VerifySandboxOwnership(r.Context(), callerID, sandboxID); err != nil {
		return 0, nil, err, false, false
	}
	if len(r.URL.RawQuery) > 0 {
		return 0, nil, &sandbox.ValidationError{Message: "query parameters are not supported on this endpoint"}, false, false
	}
	if len(r.Header.Values("Content-Length")) > 1 {
		return 0, nil, &sandbox.ValidationError{Message: "duplicate Content-Length header"}, false, false
	}
	uploadKey, ok := singleHeader(r.Header, "Idempotency-Key")
	if !ok || !daemonv1.IsValidKey(uploadKey) {
		return 0, nil, &sandbox.ValidationError{Message: "single valid Idempotency-Key header is required"}, false, false
	}
	mode, ok := singleHeader(r.Header, daemonv1.HeaderUploadMode)
	if !ok || !daemonv1.IsValidUploadMode(mode) {
		return 0, nil, &sandbox.ValidationError{Message: "single valid X-AP-Upload-Mode header is required"}, false, false
	}
	rawTarget, ok := singleHeader(r.Header, daemonv1.HeaderUploadTarget)
	if !ok {
		return 0, nil, &sandbox.ValidationError{Message: "single X-AP-Upload-Target header is required"}, false, false
	}
	target, err := daemonv1.NormalizeUploadTarget(mode, rawTarget)
	if err != nil {
		return 0, nil, &sandbox.ValidationError{Message: "invalid X-AP-Upload-Target header"}, false, false
	}
	contentSHA, ok := singleHeader(r.Header, daemonv1.HeaderContentSHA256)
	if !ok || !daemonv1.IsValidSHA256Hex(contentSHA) {
		return 0, nil, &sandbox.ValidationError{Message: "single valid X-AP-Content-SHA256 header is required"}, false, false
	}
	ct, ok := singleHeader(r.Header, "Content-Type")
	if !ok || ct != daemonv1.ExpectedUploadContentType(mode) {
		return 0, nil, sandbox.ErrUnsupportedMediaType, false, false
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	idleTO := s.effectiveSandboxStreamIdle()
	maxTO := sandbox.DefaultUploadDirTimeout
	if mode == daemonv1.UploadModeFile {
		maxTO = sandbox.DefaultUploadFileTimeout
	}
	absDeadline := time.Now().Add(maxTO)

	bodyRdr := &cpDeadlineBodyReader{
		r:           r.Body,
		ctx:         r.Context(),
		rc:          rc,
		idleTimeout: idleTO,
		absDeadline: absDeadline,
	}
	stopWatch := watchEndpointDeadline(r.Context(), absDeadline, bodyRdr.AbortRead)
	defer func() {
		stopWatch()
		bodyRdr.Detach()
		bodyEOF, bodyAborted = bodyRdr.state()
	}()

	receipt, created, err := s.sandboxes.Upload(r.Context(), sandbox.UploadParams{
		CallerID:      callerID,
		SandboxID:     sandboxID,
		UploadKey:     uploadKey,
		Mode:          mode,
		Target:        target,
		ContentSHA256: contentSHA,
		ContentType:   ct,
		ContentLength: r.ContentLength,
		IdleTimeout:   idleTO,
		Body:          bodyRdr,
	})
	if err != nil {
		return 0, nil, err, false, false
	}
	if created {
		return http.StatusCreated, receipt, nil, false, false
	}
	return http.StatusOK, receipt, nil, false, false
}

func (s *Server) effectiveSandboxStreamIdle() time.Duration {
	if s.sandboxStreamIdle > 0 {
		return s.sandboxStreamIdle
	}
	return sandbox.DefaultStreamIdleTimeout
}

func (s *Server) handleGetSandboxUploadByKey(w http.ResponseWriter, r *http.Request) {
	// Ownership & key existence lookup MUST run first (pure SQLite read, zero side effects).
	receipt, err := s.sandboxes.GetUploadByKey(r.Context(), sandboxCallerID(r), r.PathValue("sandboxId"), r.PathValue("uploadKey"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "query parameters are not supported on this endpoint")
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) handleExportSandbox(w http.ResponseWriter, r *http.Request) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")

	// Ownership/existence check MUST run first prior to JSON body or state checks.
	if err := s.sandboxes.VerifySandboxOwnership(r.Context(), callerID, sandboxID); err != nil {
		writeSandboxError(w, err)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "query parameters are not supported on this endpoint")
		return
	}
	if len(r.Header.Values("Content-Length")) > 1 || len(r.Header.Values("Content-Type")) > 1 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate request header")
		return
	}

	rc := http.NewResponseController(w)
	req, err := readSandboxJSONBody(w, r, daemonv1.ExportMaxRequestBodyBytes, smallRequestReadTimeout)
	if err != nil {
		writeSandboxError(w, err)
		return
	}

	// Start the total export budget BEFORE calling Export (which includes daemon preflight)
	// so preflight time counts against the single 300s/deadlineAt budget rather than resetting.
	exportStart := time.Now()
	res, err := s.sandboxes.Export(r.Context(), sandbox.ExportParams{
		CallerID:    callerID,
		SandboxID:   sandboxID,
		IdleTimeout: s.effectiveSandboxStreamIdle(),
		Request:     req,
	})
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	defer res.Stream.Body.Close()

	absDeadline := exportStart.Add(res.MaxDuration)
	if time.Until(absDeadline) <= 0 {
		writeSandboxError(w, sandbox.ErrOperationUnknownTimeout)
		return
	}

	// Forward ONLY prescribed verified export headers and commit HTTP 200.
	w.Header().Set("Content-Type", res.Stream.ContentType)
	w.Header().Set(daemonv1.HeaderExportFormat, res.Stream.ExportFormat)
	w.Header().Set(daemonv1.HeaderSource, res.Stream.Source)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	ew := &cpDeadlineExportWriter{
		w:           w,
		rc:          rc,
		idleTimeout: res.IdleTimeout,
		absDeadline: absDeadline,
	}
	stopWatch := watchEndpointDeadline(r.Context(), absDeadline, func() {
		ew.AbortWrite()
		_ = res.Stream.Body.Close()
	})
	defer stopWatch()

	buf := make([]byte, 32*1024)
	for {
		if r.Context().Err() != nil {
			stopWatch()
			panic(http.ErrAbortHandler)
		}
		nr, rErr := res.Stream.Body.Read(buf)
		if nr > 0 {
			if _, wErr := ew.Write(buf[:nr]); wErr != nil {
				stopWatch()
				panic(http.ErrAbortHandler)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return
			}
			// Stream aborted after 200 OK headers were sent: never append JSON or fake manifest.
			stopWatch()
			panic(http.ErrAbortHandler)
		}
	}
}

type cpDeadlineBodyReader struct {
	r           io.Reader
	ctx         context.Context
	rc          *http.ResponseController
	idleTimeout time.Duration
	absDeadline time.Time
	mu          sync.Mutex
	aborted     bool
	detached    bool
	eof         bool
}

func (c *cpDeadlineBodyReader) AbortRead() {
	c.mu.Lock()
	c.aborted = true
	if !c.detached && c.rc != nil {
		_ = c.rc.SetReadDeadline(time.Unix(1, 0))
	}
	c.mu.Unlock()
}

// Detach severs access to ResponseController before ServeHTTP returns so any late
// Read or AbortRead from an exiting transport goroutine can never touch the server
// ResponseController after the handler completes.
func (c *cpDeadlineBodyReader) Detach() {
	c.mu.Lock()
	c.detached = true
	c.rc = nil
	c.mu.Unlock()
}

func (c *cpDeadlineBodyReader) state() (eof bool, aborted bool) {
	c.mu.Lock()
	eof = c.eof
	aborted = c.aborted
	c.mu.Unlock()
	return eof, aborted
}

func (c *cpDeadlineBodyReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, c.ctx.Err()
	}
	rem := time.Until(c.absDeadline)
	if rem <= 0 {
		return 0, context.DeadlineExceeded
	}
	step := c.idleTimeout
	if rem < step {
		step = rem
	}
	c.mu.Lock()
	if c.aborted || c.detached {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if c.rc != nil {
		_ = c.rc.SetReadDeadline(time.Now().Add(step))
	}
	c.mu.Unlock()
	n, err := c.r.Read(p)
	if errors.Is(err, io.EOF) {
		c.mu.Lock()
		c.eof = true
		c.mu.Unlock()
	}
	return n, err
}

type cpDeadlineExportWriter struct {
	w           io.Writer
	rc          *http.ResponseController
	idleTimeout time.Duration
	absDeadline time.Time
	mu          sync.Mutex
	aborted     bool
}

func (c *cpDeadlineExportWriter) AbortWrite() {
	c.mu.Lock()
	c.aborted = true
	_ = c.rc.SetWriteDeadline(time.Unix(1, 0))
	c.mu.Unlock()
}

func (c *cpDeadlineExportWriter) Write(p []byte) (int, error) {
	rem := time.Until(c.absDeadline)
	if rem <= 0 {
		return 0, context.DeadlineExceeded
	}
	step := c.idleTimeout
	if rem < step {
		step = rem
	}
	c.mu.Lock()
	if c.aborted {
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	_ = c.rc.SetWriteDeadline(time.Now().Add(step))
	c.mu.Unlock()
	n, err := c.w.Write(p)
	if err != nil {
		return n, err
	}
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	if flushErr := c.rc.Flush(); flushErr != nil && !errors.Is(flushErr, http.ErrNotSupported) {
		return n, flushErr
	}
	return n, nil
}

func watchEndpointDeadline(ctx context.Context, absDeadline time.Time, onAbort func()) func() {
	done := make(chan struct{})
	exited := make(chan struct{})
	var once sync.Once
	rem := time.Until(absDeadline)
	if rem < 0 {
		rem = 0
	}
	timer := time.NewTimer(rem)
	go func() {
		defer close(exited)
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
			onAbort()
		case <-timer.C:
			onAbort()
		}
	}()
	return func() {
		once.Do(func() {
			close(done)
			<-exited
		})
	}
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
	raw, err := readSandboxJSONBody(w, r, limit, smallRequestReadTimeout)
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

func (s *Server) handleCreateSandboxExec(w http.ResponseWriter, r *http.Request) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")

	// Ownership/existence check MUST run first so cross-caller or missing sandbox
	// always returns identical 404 SANDBOX_NOT_FOUND prior to header/body/state checks.
	if err := s.sandboxes.VerifySandboxOwnership(r.Context(), callerID, sandboxID); err != nil {
		abortUnreadRequestBody(w, r)
		writeSandboxError(w, err)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "query parameters are not supported on this endpoint")
		return
	}
	if len(r.Header.Values("Content-Length")) > 1 || len(r.Header.Values("Content-Type")) > 1 {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate request header")
		return
	}
	opKey, ok := singleHeader(r.Header, "Idempotency-Key")
	if !ok || !daemonv1.IsValidKey(opKey) {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "single valid Idempotency-Key header is required")
		return
	}

	rc := http.NewResponseController(w)
	req, err := decodeSandboxExecRequest(w, r)
	if err != nil {
		writeSandboxError(w, err)
		return
	}

	// Lift global WriteTimeout during the bounded 10s daemon acceptance call so
	// an acceptance taking 5..10s is never cut off early, then restore before write.
	_ = rc.SetWriteDeadline(time.Time{})
	view, created, err := s.sandboxes.SubmitExec(r.Context(), callerID, sandboxID, opKey, req)
	_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if created {
		w.Header().Set("Location", "/v1/sandboxes/"+sandboxID+"/execs/"+view.ExecID)
		writeJSON(w, http.StatusAccepted, view)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetSandboxExec(w http.ResponseWriter, r *http.Request) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")
	execID := r.PathValue("execId")

	// Ownership & exec existence MUST run before query parameter validation.
	if err := s.sandboxes.VerifyExecOwnership(r.Context(), callerID, sandboxID, execID); err != nil {
		writeSandboxError(w, err)
		return
	}
	q := r.URL.Query()
	for k := range q {
		if k != "waitMs" {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unsupported query parameter")
			return
		}
	}
	waitMsRaw, ok := singleQueryParam(q, "waitMs")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate waitMs parameter")
		return
	}
	waitMs := 0
	if waitMsRaw != "" {
		parsed, err := strconv.Atoi(waitMsRaw)
		if err != nil || parsed < 0 || parsed > daemonv1.ExecMaxWaitMs {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "waitMs must be between 0 and 30000")
			return
		}
		waitMs = parsed
	}

	rc := http.NewResponseController(w)
	if waitMs > 0 {
		// Per-request deadline only; clear both read (background close-detect) and write
		// deadlines while waiting without ever relaxing CP global WriteTimeout.
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
	}
	view, err := s.sandboxes.GetExec(r.Context(), callerID, sandboxID, execID, waitMs)
	if waitMs > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetSandboxExecByKey(w http.ResponseWriter, r *http.Request) {
	// Ownership & key existence MUST run before query parameter validation (pure SQLite read).
	view, err := s.sandboxes.GetExecByKey(r.Context(), sandboxCallerID(r), r.PathValue("sandboxId"), r.PathValue("opKey"))
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "query parameters are not supported on this endpoint")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleKillSandboxExec(w http.ResponseWriter, r *http.Request) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")
	execID := r.PathValue("execId")

	// Ownership & exec existence MUST run before query/body validation.
	if err := s.sandboxes.VerifyExecOwnership(r.Context(), callerID, sandboxID, execID); err != nil {
		abortUnreadRequestBody(w, r)
		writeSandboxError(w, err)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "query parameters are not supported on this endpoint")
		return
	}
	if len(r.Header.Values("Content-Length")) > 1 || len(r.Header.Values("Content-Type")) > 1 {
		abortUnreadRequestBody(w, r)
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate request header")
		return
	}
	raw, err := readSandboxJSONBody(w, r, maxSandboxJSONBodyBytes, execRequestReadTimeout)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	graceSec, err := daemonv1.ParseStrictExecKillRequest(raw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}

	view, status, err := s.sandboxes.KillExec(r.Context(), callerID, sandboxID, execID, graceSec)
	if err != nil {
		writeSandboxError(w, err)
		return
	}
	writeJSON(w, status, view)
}

func (s *Server) handleGetSandboxExecLogs(w http.ResponseWriter, r *http.Request) {
	callerID := sandboxCallerID(r)
	sandboxID := r.PathValue("sandboxId")
	execID := r.PathValue("execId")

	// Ownership & exec existence MUST run before query parameter validation.
	if err := s.sandboxes.VerifyExecOwnership(r.Context(), callerID, sandboxID, execID); err != nil {
		writeSandboxError(w, err)
		return
	}
	q := r.URL.Query()
	for k := range q {
		if k != "stream" && k != "offset" && k != "maxBytes" {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unsupported query parameter")
			return
		}
	}
	streamVals, hasStream := q["stream"]
	if !hasStream || len(streamVals) != 1 || !daemonv1.IsValidLogStream(streamVals[0]) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "stream must be stdout or stderr")
		return
	}
	streamName := streamVals[0]

	offsetRaw, ok := singleQueryParam(q, "offset")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate offset parameter")
		return
	}
	var offset int64
	if offsetRaw != "" {
		parsed, err := strconv.ParseInt(offsetRaw, 10, 64)
		if err != nil || parsed < 0 {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "offset must be a non-negative integer")
			return
		}
		offset = parsed
	}

	maxBytesRaw, ok := singleQueryParam(q, "maxBytes")
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "duplicate maxBytes parameter")
		return
	}
	maxBytes := daemonv1.LogDefaultSliceBytes
	if maxBytesRaw != "" {
		parsed, err := strconv.ParseInt(maxBytesRaw, 10, 64)
		if err != nil || parsed < 1 || parsed > daemonv1.LogMaxSliceBytes {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "maxBytes must be between 1 and 4194304")
			return
		}
		maxBytes = parsed
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	slice, err := s.sandboxes.ReadExecLogs(r.Context(), callerID, sandboxID, execID, streamName, offset, maxBytes)
	_ = rc.SetWriteDeadline(time.Now().Add(execLogWriteTimeout))
	if err != nil {
		writeSandboxError(w, err)
		return
	}

	w.Header().Set("Content-Type", daemonv1.ContentTypeOctetStream)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(daemonv1.HeaderStream, slice.Stream)
	w.Header().Set(daemonv1.HeaderOffset, strconv.FormatInt(slice.Offset, 10))
	w.Header().Set(daemonv1.HeaderNextOffset, strconv.FormatInt(slice.NextOffset, 10))
	w.Header().Set(daemonv1.HeaderTotalBytes, strconv.FormatInt(slice.TotalBytes, 10))
	w.Header().Set(daemonv1.HeaderEmittedBytes, strconv.FormatInt(slice.EmittedBytes, 10))
	w.Header().Set(daemonv1.HeaderTruncated, strconv.FormatBool(slice.Truncated))
	w.Header().Set(daemonv1.HeaderEOF, strconv.FormatBool(slice.EOF))
	w.Header().Set(daemonv1.HeaderSliceSHA256, slice.SliceSHA256)
	w.Header().Set(daemonv1.HeaderSource, slice.Source)
	w.WriteHeader(http.StatusOK)
	if len(slice.Data) > 0 {
		_, _ = w.Write(slice.Data)
	}
}

func readSandboxJSONBody(w http.ResponseWriter, r *http.Request, limit int64, timeout time.Duration) ([]byte, error) {
	if r.ContentLength > limit {
		abortUnreadRequestBody(w, r)
		return nil, sandbox.ErrPayloadTooLarge
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(timeout))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		abortUnreadRequestBody(w, r)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, sandbox.ErrPayloadTooLarge
		}
		return nil, &sandbox.ValidationError{Message: "invalid JSON request body"}
	}
	_ = rc.SetReadDeadline(time.Time{})
	return raw, nil
}

func decodeSandboxExecRequest(w http.ResponseWriter, r *http.Request) (sandbox.ExecRequest, error) {
	raw, err := readSandboxJSONBody(w, r, daemonv1.ExecMaxRequestBodyBytes, execRequestReadTimeout)
	if err != nil {
		return sandbox.ExecRequest{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 || !utf8.Valid(raw) {
		return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "exec request body must be valid UTF-8 JSON"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "exec request body must be a JSON object"}
	}

	var req sandbox.ExecRequest
	seen := make(map[string]struct{}, 6)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "invalid exec JSON"}
		}
		key, ok := keyTok.(string)
		if !ok {
			return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "expected string JSON key"}
		}
		if _, dup := seen[key]; dup {
			return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "duplicate JSON key"}
		}
		seen[key] = struct{}{}

		var fieldErr error
		switch key {
		case "argv":
			req.Argv, fieldErr = decodeStrictJSONStringArrayBounded(dec, daemonv1.ExecMaxArgvCount)
		case "cwd":
			req.Cwd, fieldErr = decodeStrictJSONStringPtr(dec)
		case "env":
			req.Env, fieldErr = decodeStrictJSONStringMapBounded(dec, daemonv1.ExecMaxEnvCount)
		case "stdinBase64":
			req.StdinBase64, fieldErr = decodeStrictJSONString(dec)
		case "timeoutSeconds":
			req.TimeoutSeconds, fieldErr = decodeStrictJSONIntPtr(dec)
		case "injectGateway":
			req.InjectGateway, fieldErr = decodeStrictJSONBoolPtr(dec)
		default:
			fieldErr = errors.New("unknown or mis-cased field")
		}
		if fieldErr != nil {
			return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: fieldErr.Error()}
		}
	}

	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "expected closing brace"}
	}
	if _, err := dec.Token(); err != io.EOF {
		return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "unexpected trailing tokens"}
	}
	if _, hasArgv := seen["argv"]; !hasArgv {
		return sandbox.ExecRequest{}, &sandbox.ValidationError{Message: "missing required argv field"}
	}
	return req, nil
}

func decodeStrictJSONBoolPtr(dec *json.Decoder) (*bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	b, ok := tok.(bool)
	if !ok {
		return nil, errors.New("expected boolean")
	}
	return &b, nil
}

func decodeStrictJSONStringArrayBounded(dec *json.Decoder, maxLen int) ([]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, errors.New("expected string array")
	}
	out := make([]string, 0)
	for dec.More() {
		s, err := decodeStrictJSONString(dec)
		if err != nil {
			return nil, errors.New("array elements must be strings")
		}
		out = append(out, s)
		if len(out) > maxLen {
			return nil, errors.New("array exceeds maximum length")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return nil, errors.New("expected closing array bracket")
	}
	return out, nil
}

func decodeStrictJSONStringMapBounded(dec *json.Decoder, maxLen int) (map[string]string, error) {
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
			return nil, errors.New("duplicate JSON object key")
		}
		v, err := decodeStrictJSONString(dec)
		if err != nil {
			return nil, err
		}
		out[k] = v
		if len(out) > maxLen {
			return nil, errors.New("object exceeds maximum entries")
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
	case errors.Is(err, sandbox.ErrPathNotFound):
		writeAPIError(w, http.StatusNotFound, "SANDBOX_PATH_NOT_FOUND", "sandbox path not found")
	case errors.As(err, &valErr):
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", valErr.Message)
	case errors.Is(err, sandbox.ErrInvalidArgument):
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid sandbox request")
	case errors.Is(err, sandbox.ErrUnsupportedMediaType):
		writeAPIError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type does not match upload mode")
	case errors.Is(err, sandbox.ErrCapabilityForbidden):
		writeAPIError(w, http.StatusForbidden, "SANDBOX_CAPABILITY_FORBIDDEN", "caller is not authorized for the requested sandbox capability")
	case errors.Is(err, sandbox.ErrUploadDeadlineExceeded):
		writeAPIError(w, http.StatusRequestTimeout, "SANDBOX_UPLOAD_DEADLINE_EXCEEDED", "sandbox upload deadline exceeded before publish")
	case errors.Is(err, sandbox.ErrIdempotencyConflict):
		writeAPIError(w, http.StatusConflict, "SANDBOX_IDEMPOTENCY_CONFLICT", "Idempotency-Key was already used with different request parameters")
	case errors.Is(err, sandbox.ErrBusy):
		w.Header().Set("Retry-After", strconv.Itoa(sandbox.BusyRetryAfterSeconds))
		writeAPIError(w, http.StatusConflict, "SANDBOX_BUSY", "sandbox is busy with another operation")
	case errors.Is(err, sandbox.ErrUploadInProgress):
		writeAPIError(w, http.StatusConflict, "SANDBOX_UPLOAD_IN_PROGRESS", "upload with this Idempotency-Key is currently in progress")
	case errors.Is(err, sandbox.ErrUploadKeyFailed):
		writeAPIError(w, http.StatusConflict, "SANDBOX_UPLOAD_KEY_FAILED", "upload key already terminated with a failure; retry with a new key")
	case errors.Is(err, sandbox.ErrUploadTargetExists):
		writeAPIError(w, http.StatusConflict, "SANDBOX_UPLOAD_TARGET_EXISTS", "upload target already exists")
	case errors.Is(err, sandbox.ErrInvalidState):
		writeAPIError(w, http.StatusConflict, "SANDBOX_INVALID_STATE", "sandbox is not ready for this operation")
	case errors.Is(err, sandbox.ErrWriteFenced):
		writeAPIError(w, http.StatusConflict, "SANDBOX_WRITE_FENCED", "sandbox write operations are fenced pending recovery")
	case errors.Is(err, sandbox.ErrContentUnavailable):
		writeAPIError(w, http.StatusGone, "SANDBOX_CONTENT_UNAVAILABLE", "sandbox online content is no longer available")
	case errors.Is(err, sandbox.ErrPayloadTooLarge):
		writeAPIError(w, http.StatusRequestEntityTooLarge, "SANDBOX_PAYLOAD_TOO_LARGE", "sandbox request or archive exceeded size or entry limits")
	case errors.Is(err, sandbox.ErrLogOffsetOutOfRange):
		writeAPIError(w, http.StatusRequestedRangeNotSatisfiable, "SANDBOX_LOG_OFFSET_OUT_OF_RANGE", "requested log offset exceeds total retained bytes")
	case errors.Is(err, sandbox.ErrDigestMismatch):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_DIGEST_MISMATCH", "upload content SHA-256 did not match X-AP-Content-SHA256")
	case errors.Is(err, sandbox.ErrArchiveInvalid):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_ARCHIVE_INVALID", "archive or filesystem entry violated safety constraints")
	case errors.Is(err, sandbox.ErrInjectGatewayDisallowed):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_INJECT_GATEWAY_DISALLOWED", "injectGateway is not allowed for this sandbox")
	case errors.Is(err, sandbox.ErrExecCwdMissing):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_EXEC_CWD_MISSING", "exec working directory does not exist in sandbox")
	case errors.Is(err, sandbox.ErrExecLimitReached):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_EXEC_LIMIT_REACHED", "sandbox reached maximum exec limit")
	case errors.Is(err, sandbox.ErrInternetCapabilityDisabled):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_INTERNET_CAPABILITY_DISABLED", "sandbox internet capability is not enabled")
	case errors.Is(err, sandbox.ErrModelCapabilityDisabled):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_MODEL_CAPABILITY_DISABLED", "sandbox model capability is not enabled")
	case errors.Is(err, sandbox.ErrQuotaExceeded):
		writeAPIError(w, http.StatusUnprocessableEntity, "SANDBOX_QUOTA_EXCEEDED", "sandbox request exceeds configured caller or global quota")
	case errors.Is(err, sandbox.ErrQueueFull):
		w.Header().Set("Retry-After", strconv.Itoa(sandbox.QueueFullRetryAfterSeconds))
		writeAPIError(w, http.StatusTooManyRequests, "SANDBOX_QUEUE_FULL", "sandbox queue is full")
	case errors.Is(err, sandbox.ErrOperationUnknownTimeout):
		writeAPIError(w, http.StatusGatewayTimeout, "SANDBOX_OPERATION_UNKNOWN", "sandbox operation timed out with unknown outcome; query by key")
	case errors.Is(err, sandbox.ErrOperationUnknown):
		writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_OPERATION_UNKNOWN", "sandbox operation outcome is unknown; query by key")
	case errors.Is(err, sandbox.ErrDaemonNotReady):
		writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_UNAVAILABLE", "sandbox daemon image is not configured")
	case errors.Is(err, sandbox.ErrUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "SANDBOX_UNAVAILABLE", "sandbox service is not available")
	default:
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "internal server error")
	}
}
