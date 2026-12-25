package sandboxdaemon

import (
	"bytes"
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
}

// Server wraps the configured TLS 1.3 http.Server for the 4 A2 daemon endpoints.
type Server struct {
	httpServer *http.Server
	state      *StateMachine
	layout     Layout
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
	srv := &Server{
		state:     cfg.State,
		layout:    cfg.Layout,
		sandboxID: cfg.State.sandboxID,
		podUID:    cfg.State.podUID,
	}
	mux := http.NewServeMux()
	mux.HandleFunc(daemonv1.PathReady, srv.handleReady)
	mux.HandleFunc(daemonv1.PathStatus, srv.handleStatus)
	mux.HandleFunc(daemonv1.PathIdleFence, srv.handleIdleFence)
	mux.HandleFunc(daemonv1.PathStop, srv.handleStop)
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
