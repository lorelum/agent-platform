package sandboxdaemon

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	maxControlBodyBytes   = 8 << 10 // 8 KiB
	maxControlHeaderBytes = 16 << 10
	serverReadHeaderTO    = 5 * time.Second
	serverReadTO          = 10 * time.Second
	serverWriteTO         = 10 * time.Second
	serverIdleTO          = 30 * time.Second
)

// ServerConfig configures the hardened mTLS daemon HTTPS server.
type ServerConfig struct {
	ListenAddr string
	TLSDir     string
	State      *StateMachine
	Layout     Layout
	Now        func() time.Time
	Limits     *StreamLimits
	Exec       *ExecConfig
}

// Server wraps the configured TLS 1.3 http.Server for the A2, A4, and A5 daemon endpoints.
type Server struct {
	httpServer *http.Server
	state      *StateMachine
	layout     Layout
	limits     StreamLimits
	execRunner *execRunner
	sandboxID  string
	podUID     string
}

// NewServer loads mTLS credentials into memory (failing closed on unreadable or
// mismatched certificates) and constructs the hardened HTTPS server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.State == nil {
		return nil, errors.New("sandboxdaemon: state machine is required")
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = fmt.Sprintf(":%d", daemonv1.ListenPort)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tlsCfg, err := loadDaemonTLSConfig(cfg.TLSDir, cfg.State.sandboxID, nowFn())
	if err != nil {
		return nil, err
	}
	var limits StreamLimits
	if cfg.Limits != nil {
		limits = *cfg.Limits
	}
	var execCfg ExecConfig
	if cfg.Exec != nil {
		execCfg = *cfg.Exec
	}
	srv := &Server{
		state:      cfg.State,
		layout:     cfg.Layout,
		limits:     limits.withDefaults(),
		execRunner: newExecRunner(cfg.State, cfg.Layout, execCfg),
		sandboxID:  cfg.State.sandboxID,
		podUID:     cfg.State.podUID,
	}
	mux := http.NewServeMux()
	mux.HandleFunc(daemonv1.PathReady, srv.handleReady)
	mux.HandleFunc(daemonv1.PathStatus, srv.handleStatus)
	mux.HandleFunc(daemonv1.PathIdleFence, srv.handleIdleFence)
	mux.HandleFunc(daemonv1.PathStop, srv.handleStop)
	mux.HandleFunc(daemonv1.PathUploadsPrefix, srv.handleUploads)
	mux.HandleFunc(daemonv1.PathExports, srv.handleExports)
	mux.HandleFunc(daemonv1.PathFiles, srv.handleFile)
	mux.HandleFunc(daemonv1.PathExecs, srv.handleExecsRoot)
	mux.HandleFunc(daemonv1.PathExecsPrefix, srv.handleExecsSub)
	mux.HandleFunc("/", srv.handleNotFound)

	srv.httpServer = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.withIdentityMiddleware(mux),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: serverReadHeaderTO,
		ReadTimeout:       serverReadTO,
		WriteTimeout:      serverWriteTO,
		IdleTimeout:       serverIdleTO,
		MaxHeaderBytes:    maxControlHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	return srv, nil
}

// HTTPServer exposes the underlying *http.Server for listener binding and graceful shutdown.
func (s *Server) HTTPServer() *http.Server { return s.httpServer }

func loadDaemonTLSConfig(tlsDir, sandboxID string, now time.Time) (*tls.Config, error) {
	if tlsDir == "" {
		return nil, errors.New("sandboxdaemon: tls dir is required")
	}
	certPEM, err := os.ReadFile(filepath.Join(tlsDir, daemonv1.TLSCertFile))
	if err != nil {
		return nil, fmt.Errorf("read daemon server cert: %w", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(tlsDir, daemonv1.TLSKeyFile))
	if err != nil {
		return nil, fmt.Errorf("read daemon server key: %w", err)
	}
	clientCAPEM, err := os.ReadFile(filepath.Join(tlsDir, daemonv1.TLSClientCAFile))
	if err != nil {
		return nil, fmt.Errorf("read sandbox client CA: %w", err)
	}

	// Strictly parse every PEM block in tls.crt before tls.X509KeyPair (which skips
	// non-CERTIFICATE blocks or trailing garbage) so corrupted chains fail closed.
	chain, err := parseStrictCertChainPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid daemon server certificate chain: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(pair.Certificate) != len(chain) {
		return nil, errors.New("invalid daemon server TLS key pair")
	}
	leaf := chain[0]
	if err := daemonv1.VerifyPeerIdentity(leaf, daemonv1.InstanceSPIFFE(sandboxID), x509.ExtKeyUsageServerAuth); err != nil {
		return nil, fmt.Errorf("daemon server leaf identity invalid: %w", err)
	}
	if !slices.Contains(leaf.DNSNames, daemonv1.InstanceSNI(sandboxID)) {
		return nil, errors.New("daemon server leaf missing required instance DNS SAN")
	}
	if now.Before(leaf.NotBefore) || !leaf.NotAfter.After(now) {
		return nil, errors.New("daemon server leaf certificate is expired or not yet valid")
	}

	clientCA, err := parseSingleCACertPEM(clientCAPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid sandbox client CA: %w", err)
	}
	// Independence check without requiring a bundled server CA: reject a leaf or any
	// intermediate/bundled cert sharing clientCA's public key or signed by clientCA.
	for _, cert := range chain {
		if bytes.Equal(cert.RawSubjectPublicKeyInfo, clientCA.RawSubjectPublicKeyInfo) || cert.CheckSignatureFrom(clientCA) == nil {
			return nil, errors.New("sandbox server certificate chain must be independent of client CA")
		}
	}

	clientPool := x509.NewCertPool()
	clientPool.AddCert(clientCA)

	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientPool,
		VerifyPeerCertificate: func(_ [][]byte, verifiedChains [][]*x509.Certificate) error {
			if len(verifiedChains) == 0 || len(verifiedChains[0]) == 0 {
				return errors.New("client authentication failed")
			}
			if err := daemonv1.VerifyPeerIdentity(verifiedChains[0][0], daemonv1.CPClientSPIFFE, x509.ExtKeyUsageClientAuth); err != nil {
				return errors.New("client authentication failed")
			}
			return nil
		},
	}, nil
}

func parseStrictCertChainPEM(data []byte) ([]*x509.Certificate, error) {
	const (
		beginMarker = "-----BEGIN CERTIFICATE-----"
		endMarker   = "-----END CERTIFICATE-----"
	)
	var certs []*x509.Certificate
	rest := bytes.TrimSpace(data)
	for len(rest) > 0 {
		// Reject any leading garbage or unexpected PEM block type before BEGIN, and
		// bound pem.Decode to the first END marker so it cannot skip a broken block.
		if !bytes.HasPrefix(rest, []byte(beginMarker)) {
			return nil, errors.New("unexpected data before PEM certificate block")
		}
		afterBegin := rest[len(beginMarker):]
		endIdx := bytes.Index(afterBegin, []byte(endMarker))
		if endIdx < 0 {
			return nil, errors.New("unterminated PEM certificate block")
		}
		if bytes.Contains(afterBegin[:endIdx], []byte("-----BEGIN ")) {
			return nil, errors.New("malformed or nested PEM certificate block")
		}
		chunkEnd := len(beginMarker) + endIdx + len(endMarker)
		block, trailing := pem.Decode(rest[:chunkEnd])
		if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(trailing)) != 0 {
			return nil, errors.New("corrupted PEM certificate block")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("corrupted certificate block: %w", err)
		}
		certs = append(certs, cert)
		rest = bytes.TrimSpace(rest[chunkEnd:])
	}
	if len(certs) == 0 {
		return nil, errors.New("empty certificate chain")
	}
	return certs, nil
}

func parseSingleCACertPEM(data []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected exactly one PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if !cert.IsCA || cert.CheckSignatureFrom(cert) != nil {
		return nil, errors.New("certificate is not a self-signed root CA")
	}
	return cert, nil
}

func singleHeaderValue(h http.Header, key string) (string, bool) {
	vals := h.Values(key)
	if len(vals) != 1 {
		return "", false
	}
	return vals[0], true
}

func (s *Server) withIdentityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
		w.Header().Set(daemonv1.HeaderSandboxID, s.sandboxID)
		w.Header().Set(daemonv1.HeaderPodUID, s.podUID)
		w.Header().Set("Cache-Control", "no-store")

		// TLS VerifyPeerCertificate already validated the client leaf; guard against miswired non-TLS use.
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			writeError(w, http.StatusForbidden, daemonv1.ErrorResponse{
				Code:    "UNAUTHORIZED",
				Message: "client certificate authentication required",
			})
			return
		}

		proto, ok := singleHeaderValue(r.Header, daemonv1.HeaderProtocol)
		if !ok || proto != daemonv1.ProtocolVersion {
			writeError(w, http.StatusUpgradeRequired, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeProtocolVersionUnsupported,
				Message: "unsupported sandbox daemon protocol version",
				Details: map[string]any{"supportedVersions": []string{daemonv1.ProtocolVersion}},
			})
			return
		}
		gotID, ok := singleHeaderValue(r.Header, daemonv1.HeaderSandboxID)
		if !ok || gotID != s.sandboxID {
			writeError(w, http.StatusConflict, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInstanceMismatch,
				Message: "request sandbox ID does not match running instance",
			})
			return
		}
		gotUID, ok := singleHeaderValue(r.Header, daemonv1.HeaderPodUID)
		if !ok || gotUID != s.podUID {
			writeError(w, http.StatusConflict, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodePodUIDMismatch,
				Message: "request Pod UID does not match running instance",
			})
			return
		}
		traceVals := r.Header.Values(daemonv1.HeaderTraceID)
		if len(traceVals) > 1 || (len(traceVals) == 1 && !daemonv1.SanitizeTraceID(traceVals[0])) {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "invalid trace header",
			})
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, daemonv1.ErrorResponse{
		Code:    daemonv1.ErrCodeNotFound,
		Message: "endpoint not found",
	})
}

func (s *Server) handleExecsRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != daemonv1.PathExecs {
		s.handleNotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if len(r.URL.RawQuery) > 0 {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "query parameters are not allowed on GET /v1/execs",
			})
			return
		}
		writeJSON(w, http.StatusOK, s.state.ListExecs())
		return
	case http.MethodPost:
	default:
		writeMethodNotAllowed(w)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "query parameters are not allowed on POST /v1/execs",
		})
		return
	}
	if r.ContentLength > daemonv1.ExecInternalMaxRequestBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodePayloadTooLarge,
			Message: "exec request body too large",
		})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, daemonv1.ExecInternalMaxRequestBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodePayloadTooLarge,
				Message: "exec request body too large",
			})
			return
		}
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "failed to read exec request body",
		})
		return
	}
	req, stdinBytes, parseErr := daemonv1.ParseStrictDaemonExecRequest(raw)
	if parseErr != nil {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: parseErr.Error(),
		})
		return
	}
	effDeadline, err := time.Parse(time.RFC3339Nano, req.EffectiveDeadlineAt)
	if err != nil {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid effectiveDeadlineAt",
		})
		return
	}

	var gwCreds *ExecGatewayCredentials
	hasTokenHdr := len(r.Header.Values(daemonv1.HeaderGatewayToken)) > 0
	hasURLHdr := len(r.Header.Values(daemonv1.HeaderGatewayURL)) > 0
	if !req.InjectGateway {
		if hasTokenHdr || hasURLHdr {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "gateway credential headers are forbidden when injectGateway is false",
			})
			return
		}
	} else {
		gwToken, okTok := singleHeaderValue(r.Header, daemonv1.HeaderGatewayToken)
		gwURL, okURL := singleHeaderValue(r.Header, daemonv1.HeaderGatewayURL)
		if okTok && okURL && daemonv1.ValidateGatewayExecCredentials(gwURL, gwToken) == nil {
			gwCreds = &ExecGatewayCredentials{URL: gwURL, Token: gwToken}
		}
	}

	session, replay, errResp, code := s.state.BeginExec(ExecBeginParams{
		ExecID:                req.ExecID,
		OpKey:                 req.OpKey,
		RequestFingerprint:    req.RequestFingerprint,
		EffectiveDeadline:     effDeadline,
		InjectGateway:         req.InjectGateway,
		HasGatewayCredentials: gwCreds != nil,
	})
	if replay != nil {
		writeJSON(w, http.StatusOK, replay)
		return
	}
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}

	state, opError := s.execRunner.StartAndRun(session, req, stdinBytes, gwCreds)
	if opError != nil {
		writeError(w, opError.status, daemonv1.ErrorResponse{
			Code:    opError.code,
			Message: opError.message,
		})
		return
	}
	writeJSON(w, http.StatusAccepted, state)
}

func (s *Server) handleExecsSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, daemonv1.PathExecsPrefix)
	if rest == "" {
		s.handleNotFound(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	execID := parts[0]
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleGetExec(w, r, execID)
		return
	}
	if len(parts) != 2 {
		s.handleNotFound(w, r)
		return
	}
	switch parts[1] {
	case "fence-absent":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		if len(r.URL.RawQuery) > 0 || !daemonv1.IsValidExecID(execID) {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "invalid execId",
			})
			return
		}
		var empty struct{}
		if !decodeJSONBody(w, r, &empty, true) {
			return
		}
		writeJSON(w, http.StatusOK, s.state.FenceExecAbsent(execID))
	case "kill":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleKillExec(w, r, execID)
	case "logs":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleExecLogs(w, r, execID)
	default:
		s.handleNotFound(w, r)
	}
}

func (s *Server) handleGetExec(w http.ResponseWriter, r *http.Request, execID string) {
	if !daemonv1.IsValidExecID(execID) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid execId",
		})
		return
	}
	q := r.URL.Query()
	for k := range q {
		if k != "waitMs" {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "unsupported query parameter",
			})
			return
		}
	}
	waitMs := 0
	if vals, ok := q["waitMs"]; ok {
		if len(vals) != 1 {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "duplicate waitMs parameter",
			})
			return
		}
		parsed, err := strconv.Atoi(vals[0])
		if err != nil || parsed < 0 || parsed > daemonv1.ExecMaxWaitMs {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "waitMs must be between 0 and 30000",
			})
			return
		}
		waitMs = parsed
	}

	state, doneCh, errResp, code := s.state.GetExec(execID)
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}

	if waitMs > 0 && !daemonv1.IsTerminalDaemonExecStatus(state.Status) {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
		timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
		select {
		case <-doneCh:
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
		timer.Stop()
		_ = rc.SetWriteDeadline(time.Now().Add(serverWriteTO))
		state, _, errResp, code = s.state.GetExec(execID)
		if errResp != nil {
			writeError(w, code, *errResp)
			return
		}
	}

	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleKillExec(w http.ResponseWriter, r *http.Request, execID string) {
	if len(r.URL.RawQuery) > 0 || !daemonv1.IsValidExecID(execID) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid kill request",
		})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodePayloadTooLarge,
				Message: "kill request body too large",
			})
			return
		}
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "failed to read kill request body",
		})
		return
	}
	graceSec, err := daemonv1.ParseStrictExecKillRequest(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: err.Error(),
		})
		return
	}
	state, errResp, code := s.state.KillExec(execID, time.Duration(graceSec)*time.Second)
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}
	writeJSON(w, code, state)
}

func (s *Server) handleExecLogs(w http.ResponseWriter, r *http.Request, execID string) {
	if !daemonv1.IsValidExecID(execID) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid execId",
		})
		return
	}
	q := r.URL.Query()
	for k := range q {
		if k != "stream" && k != "offset" && k != "maxBytes" {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "unsupported query parameter",
			})
			return
		}
	}
	streamVals, ok := q["stream"]
	if !ok || len(streamVals) != 1 || !daemonv1.IsValidLogStream(streamVals[0]) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "stream must be stdout or stderr",
		})
		return
	}
	streamName := streamVals[0]

	var offset int64
	if offVals, ok := q["offset"]; ok {
		if len(offVals) != 1 {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "duplicate offset parameter",
			})
			return
		}
		parsed, err := strconv.ParseInt(offVals[0], 10, 64)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "offset must be a non-negative integer",
			})
			return
		}
		offset = parsed
	}

	maxBytes := daemonv1.LogDefaultSliceBytes
	if maxVals, ok := q["maxBytes"]; ok {
		if len(maxVals) != 1 {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "duplicate maxBytes parameter",
			})
			return
		}
		parsed, err := strconv.ParseInt(maxVals[0], 10, 64)
		if err != nil || parsed < 1 || parsed > daemonv1.LogMaxSliceBytes {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "maxBytes must be between 1 and 4194304",
			})
			return
		}
		maxBytes = parsed
	}

	slice, opError := s.execRunner.readLogSlice(execID, streamName, offset, maxBytes)
	if opError != nil {
		writeError(w, opError.status, daemonv1.ErrorResponse{
			Code:    opError.code,
			Message: opError.message,
		})
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))

	w.Header().Set("Content-Type", daemonv1.ContentTypeOctetStream)
	w.Header().Set(daemonv1.HeaderStream, slice.Stream)
	w.Header().Set(daemonv1.HeaderOffset, strconv.FormatInt(slice.Offset, 10))
	w.Header().Set(daemonv1.HeaderNextOffset, strconv.FormatInt(slice.NextOffset, 10))
	w.Header().Set(daemonv1.HeaderTotalBytes, strconv.FormatInt(slice.TotalBytes, 10))
	w.Header().Set(daemonv1.HeaderEmittedBytes, strconv.FormatInt(slice.EmittedBytes, 10))
	w.Header().Set(daemonv1.HeaderTruncated, strconv.FormatBool(slice.Truncated))
	w.Header().Set(daemonv1.HeaderEOF, strconv.FormatBool(slice.EOF))
	w.Header().Set(daemonv1.HeaderSliceSHA256, slice.SliceSHA256)
	w.Header().Set(daemonv1.HeaderSource, daemonv1.SourceSandbox)
	w.WriteHeader(http.StatusOK)
	if len(slice.Data) > 0 {
		_, _ = w.Write(slice.Data)
	}
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if err := s.layout.CheckRuntimeWritable(); err != nil {
		writeError(w, http.StatusServiceUnavailable, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeLayoutNotReady,
			Message: "sandbox volume layout is not writable",
		})
		return
	}
	resp, errResp, code := s.state.ReadySnapshot()
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	writeJSON(w, http.StatusOK, s.state.Status())
}

func (s *Server) handleIdleFence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var empty struct{}
	if !decodeJSONBody(w, r, &empty, true) {
		return
	}
	resp, errResp, code := s.state.IdleFence()
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}
	writeJSON(w, code, resp)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req daemonv1.StopRequest
	if !decodeJSONBody(w, r, &req, false) {
		return
	}
	graceSec := daemonv1.DefaultGraceSeconds
	if req.GracePeriodSeconds != nil {
		graceSec = *req.GracePeriodSeconds
		if graceSec < daemonv1.MinGracePeriodSeconds || graceSec > daemonv1.MaxGracePeriodSeconds {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "gracePeriodSeconds out of range",
			})
			return
		}
	}
	resp, errResp, code := s.state.Stop(req.Reason, time.Duration(graceSec)*time.Second)
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}
	writeJSON(w, code, resp)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "request body too large",
			})
			return false
		}
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "failed to read request body",
		})
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if allowEmpty {
			return true
		}
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "request body is required",
		})
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid request body",
		})
		return false
	}
	return true
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, daemonv1.ErrorResponse{
		Code:    daemonv1.ErrCodeMethodNotAllowed,
		Message: "method not allowed",
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, errResp daemonv1.ErrorResponse) {
	writeJSON(w, status, errResp)
}

func (s *Server) handleUploads(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, daemonv1.PathUploadsPrefix)
	if rest == "" {
		s.handleNotFound(w, r)
		return
	}
	if strings.HasSuffix(rest, "/fence-absent") {
		key := strings.TrimSuffix(rest, "/fence-absent")
		if strings.Contains(key, "/") {
			s.handleNotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		if len(r.URL.RawQuery) > 0 || !daemonv1.IsValidKey(key) {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "invalid upload key",
			})
			return
		}
		var empty struct{}
		if !decodeJSONBody(w, r, &empty, true) {
			return
		}
		writeJSON(w, http.StatusOK, s.state.FenceUploadAbsent(key))
		return
	}
	if strings.Contains(rest, "/") {
		s.handleNotFound(w, r)
		return
	}
	key := rest
	switch r.Method {
	case http.MethodGet:
		if len(r.URL.RawQuery) > 0 || !daemonv1.IsValidKey(key) {
			writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInvalidArgument,
				Message: "invalid upload key",
			})
			return
		}
		resp, errResp, code := s.state.GetUpload(key)
		if errResp != nil {
			writeError(w, code, *errResp)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPost:
		s.handlePostUpload(w, r, key)
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *Server) handlePostUpload(w http.ResponseWriter, r *http.Request, uploadKey string) {
	if len(r.URL.RawQuery) > 0 || !daemonv1.IsValidKey(uploadKey) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid upload request",
		})
		return
	}
	mode, ok := singleHeaderValue(r.Header, daemonv1.HeaderUploadMode)
	if !ok || !daemonv1.IsValidUploadMode(mode) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid or missing X-AP-Upload-Mode",
		})
		return
	}
	rawTarget, ok := singleHeaderValue(r.Header, daemonv1.HeaderUploadTarget)
	if !ok {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "missing X-AP-Upload-Target",
		})
		return
	}
	target, err := daemonv1.NormalizeUploadTarget(mode, rawTarget)
	if err != nil {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid X-AP-Upload-Target",
		})
		return
	}
	contentSHA, ok := singleHeaderValue(r.Header, daemonv1.HeaderContentSHA256)
	if !ok || !daemonv1.IsValidSHA256Hex(contentSHA) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid or missing X-AP-Content-SHA256",
		})
		return
	}
	deadlineRaw, ok := singleHeaderValue(r.Header, daemonv1.HeaderUploadDeadline)
	if !ok {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "missing X-AP-Upload-Deadline",
		})
		return
	}
	uploadDeadline, err := time.Parse(time.RFC3339, deadlineRaw)
	if err != nil || uploadDeadline.After(s.state.DeadlineAt()) {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid X-AP-Upload-Deadline",
		})
		return
	}
	ct, ok := singleHeaderValue(r.Header, "Content-Type")
	if !ok || ct != daemonv1.ExpectedUploadContentType(mode) {
		writeError(w, http.StatusUnsupportedMediaType, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeUnsupportedMediaType,
			Message: "Content-Type does not match X-AP-Upload-Mode",
		})
		return
	}

	session, replay, errResp, code := s.state.BeginUpload(context.Background(), UploadBeginParams{
		UploadKey:        uploadKey,
		Mode:             mode,
		Target:           target,
		ContentSHA256:    contentSHA,
		UploadDeadlineAt: uploadDeadline,
	})
	if replay != nil {
		writeJSON(w, http.StatusOK, replay)
		return
	}
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}

	rc := http.NewResponseController(w)
	// Lift the global 10s WriteTimeout while receiving a slow upload so writing
	// the final receipt after a multi-minute transfer never trips WriteTimeout.
	_ = rc.SetWriteDeadline(time.Time{})

	effectiveDeadline := session.UploadDeadlineAt
	if session.SandboxDeadline.Before(effectiveDeadline) {
		effectiveDeadline = session.SandboxDeadline
	}
	bodyRdr := &deadlineBodyReader{
		r:           r.Body,
		rc:          rc,
		nowFn:       s.state.Now,
		idleTimeout: s.limits.UploadIdleTimeout,
		deadlineAt:  effectiveDeadline,
	}
	stopWatch := watchStreamDeadline(session.OpCtx, nil, s.state.Now, effectiveDeadline, bodyRdr.abortRead)
	defer stopWatch()
	// Stop the read watcher right when body EOF is reached (BEFORE session.Commit
	// releases activeOp and cancels session.OpCtx) so normal slot release is never
	// mistaken for a cancellation that invalidates the connection's read deadline.
	bodyRdr.onEOF = stopWatch

	var (
		receipt daemonv1.UploadState
		opError *daemonOpError
	)
	switch mode {
	case daemonv1.UploadModeDirectory:
		receipt, opError = executeDirectoryUpload(session, s.layout, target, contentSHA, bodyRdr, s.limits)
	case daemonv1.UploadModeFile:
		receipt, opError = executeFileUpload(session, s.layout, target, contentSHA, bodyRdr, s.limits)
	}
	stopWatch()
	_ = rc.SetWriteDeadline(time.Now().Add(serverWriteTO))

	if opError != nil {
		session.Fail(opError.status, opError.code, opError.message)
		writeError(w, opError.status, daemonv1.ErrorResponse{
			Code:    opError.code,
			Message: opError.message,
		})
		return
	}
	writeJSON(w, http.StatusCreated, receipt)
}

func (s *Server) handleExports(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "query parameters are not allowed on export",
		})
		return
	}
	req, errResp, code := decodeStrictExportRequest(w, r)
	if errResp != nil {
		writeError(w, code, *errResp)
		return
	}

	s.serveExport(w, r, req, "")
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	path, err := daemonv1.ParseFileQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{Code: daemonv1.ErrCodeInvalidArgument, Message: err.Error()})
		return
	}
	s.serveExport(w, r, daemonv1.ExportRequest{}, path)
}

func (s *Server) serveExport(w http.ResponseWriter, r *http.Request, req daemonv1.ExportRequest, filePath string) {
	exportID, err := randomHex(8)
	if err != nil {
		exportID = "export"
	}
	opCtx, release, actErr, actCode := s.state.tryAcquireActivity(context.Background(), daemonv1.ActiveOpKindExport, exportID, filePath == "")
	if actErr != nil {
		writeError(w, actCode, *actErr)
		return
	}
	defer release()

	workRoot, err := os.OpenRoot(s.layout.WorkRoot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeLayoutNotReady,
			Message: "work root unavailable",
		})
		return
	}
	defer workRoot.Close()

	now := s.state.Now()
	exportDeadline := now.Add(time.Duration(daemonv1.ExportTimeoutSeconds) * time.Second)
	if s.state.DeadlineAt().Before(exportDeadline) {
		exportDeadline = s.state.DeadlineAt()
	}
	if !now.Before(exportDeadline) {
		writeError(w, http.StatusConflict, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeDeadlineExpired,
			Message: "sandbox deadline has expired",
		})
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})

	if filePath != "" {
		_ = rc.SetWriteDeadline(time.Now().Add(exportDeadline.Sub(now)))
	}
	// Bound BOTH preflight and streaming by the same 300s/sandbox-deadline budget and cancellation.
	streamCtx, cancelStream := context.WithCancel(opCtx)
	defer cancelStream()
	dw := &deadlineResponseWriter{
		w:           w,
		rc:          rc,
		nowFn:       s.state.Now,
		idleTimeout: s.limits.ExportIdleTimeout,
		deadlineAt:  exportDeadline,
	}
	stopWatch := watchStreamDeadline(streamCtx, r.Context(), s.state.Now, exportDeadline, func() {
		cancelStream()
		dw.abortWrite()
	})
	defer stopWatch()

	var entries []exportEntry
	var pErr *daemonOpError
	if filePath != "" {
		pErr = streamFile(streamCtx, w, dw, workRoot, filePath, s.limits.ExportMaxFileBytes)
		if pErr == nil {
			return
		}
	} else {
		entries, pErr = planExport(streamCtx, workRoot, req, s.limits)
	}
	if pErr != nil {
		stopWatch()
		_ = rc.SetWriteDeadline(time.Now().Add(serverWriteTO))
		writeError(w, pErr.status, daemonv1.ErrorResponse{
			Code:    pErr.code,
			Message: pErr.message,
		})
		return
	}

	if err := streamExport(streamCtx, w, dw, workRoot, entries, s.sandboxID, s.podUID, now, s.limits); err != nil {
		// Headers (200 OK) are already committed; abort abruptly without emitting
		// a complete manifest or closing multipart boundary.
		stopWatch()
		panic(http.ErrAbortHandler)
	}
}

func decodeStrictExportRequest(w http.ResponseWriter, r *http.Request) (daemonv1.ExportRequest, *daemonv1.ErrorResponse, int) {
	if r.ContentLength > daemonv1.ExportMaxRequestBodyBytes {
		return daemonv1.ExportRequest{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodePayloadTooLarge,
			Message: "export request body too large",
		}, http.StatusRequestEntityTooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, daemonv1.ExportMaxRequestBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return daemonv1.ExportRequest{}, &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodePayloadTooLarge,
				Message: "export request body too large",
			}, http.StatusRequestEntityTooLarge
		}
		return daemonv1.ExportRequest{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "failed to read export request body",
		}, http.StatusBadRequest
	}
	req, parseErr := daemonv1.ParseStrictExportRequest(raw)
	if parseErr != nil {
		return daemonv1.ExportRequest{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: parseErr.Error(),
		}, http.StatusBadRequest
	}
	return req, nil, http.StatusOK
}

type deadlineBodyReader struct {
	r           io.Reader
	rc          *http.ResponseController
	nowFn       func() time.Time
	idleTimeout time.Duration
	deadlineAt  time.Time
	onEOF       func()
	mu          sync.Mutex
	aborted     bool
}

func (d *deadlineBodyReader) abortRead() {
	d.mu.Lock()
	d.aborted = true
	_ = d.rc.SetReadDeadline(time.Unix(1, 0))
	d.mu.Unlock()
}

func (d *deadlineBodyReader) Read(p []byte) (int, error) {
	rem := d.deadlineAt.Sub(d.nowFn())
	if rem <= 0 {
		return 0, context.DeadlineExceeded
	}
	step := d.idleTimeout
	if rem < step {
		step = rem
	}
	d.mu.Lock()
	if d.aborted {
		d.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	_ = d.rc.SetReadDeadline(time.Now().Add(step))
	d.mu.Unlock()
	n, err := d.r.Read(p)
	if errors.Is(err, io.EOF) && d.onEOF != nil {
		d.onEOF()
	}
	return n, err
}

type deadlineResponseWriter struct {
	w           io.Writer
	rc          *http.ResponseController
	nowFn       func() time.Time
	idleTimeout time.Duration
	deadlineAt  time.Time
	mu          sync.Mutex
	aborted     bool
}

func (d *deadlineResponseWriter) abortWrite() {
	d.mu.Lock()
	d.aborted = true
	_ = d.rc.SetWriteDeadline(time.Unix(1, 0))
	d.mu.Unlock()
}

func (d *deadlineResponseWriter) Write(p []byte) (int, error) {
	rem := d.deadlineAt.Sub(d.nowFn())
	if rem <= 0 {
		return 0, context.DeadlineExceeded
	}
	step := d.idleTimeout
	if rem < step {
		step = rem
	}
	d.mu.Lock()
	if d.aborted {
		d.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	_ = d.rc.SetWriteDeadline(time.Now().Add(step))
	d.mu.Unlock()
	n, err := d.w.Write(p)
	if err != nil {
		return n, err
	}
	if flushErr := d.rc.Flush(); flushErr != nil && !errors.Is(flushErr, http.ErrNotSupported) {
		return n, flushErr
	}
	return n, nil
}

func watchStreamDeadline(primaryCtx, secondaryCtx context.Context, nowFn func() time.Time, deadlineAt time.Time, onAbort func()) func() {
	done := make(chan struct{})
	exited := make(chan struct{})
	var once sync.Once
	rem := deadlineAt.Sub(nowFn())
	if rem < 0 {
		rem = 0
	}
	var secDone <-chan struct{}
	if secondaryCtx != nil {
		secDone = secondaryCtx.Done()
	}
	timer := time.NewTimer(rem)
	go func() {
		defer close(exited)
		defer timer.Stop()
		select {
		case <-done:
		case <-primaryCtx.Done():
			onAbort()
		case <-secDone:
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
