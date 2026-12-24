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
	// Now overrides time.Now when validating loaded certificates at startup.
	Now func() time.Time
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
		// Discard raw net/http TLS handshake error strings so unauthenticated
		// peer/cert details never leak to container logs.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return srv, nil
}

// HTTPServer exposes the underlying *http.Server for listener binding and graceful shutdown.
func (s *Server) HTTPServer() *http.Server {
	return s.httpServer
}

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

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(pair.Certificate) == 0 {
		return nil, errors.New("invalid daemon server TLS key pair")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, errors.New("parse daemon server leaf certificate")
	}
	if err := daemonv1.VerifyPeerIdentity(leaf, daemonv1.InstanceSPIFFE(sandboxID), x509.ExtKeyUsageServerAuth); err != nil {
		return nil, fmt.Errorf("daemon server leaf identity invalid: %w", err)
	}
	wantDNS := daemonv1.InstanceSNI(sandboxID)
	if !slices.Contains(leaf.DNSNames, wantDNS) {
		return nil, errors.New("daemon server leaf missing required instance DNS SAN")
	}
	if now.Before(leaf.NotBefore) || !leaf.NotAfter.After(now) {
		return nil, errors.New("daemon server leaf certificate is expired or not yet valid")
	}

	clientCA, err := parseSingleCACertPEM(clientCAPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid sandbox client CA: %w", err)
	}
	if len(pair.Certificate) > 1 {
		if issuer, err := x509.ParseCertificate(pair.Certificate[1]); err == nil {
			if bytes.Equal(issuer.RawSubjectPublicKeyInfo, clientCA.RawSubjectPublicKeyInfo) {
				return nil, errors.New("sandbox server CA and client CA must be independent")
			}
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

func (s *Server) withIdentityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo protocol version and instance/pod identity on every response.
		w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
		w.Header().Set(daemonv1.HeaderSandboxID, s.sandboxID)
		w.Header().Set(daemonv1.HeaderPodUID, s.podUID)
		w.Header().Set("Cache-Control", "no-store")

		// Defense-in-depth: never serve unauthenticated requests even if miswired.
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			writeError(w, http.StatusForbidden, daemonv1.ErrorResponse{
				Code:    "UNAUTHORIZED",
				Message: "client certificate authentication required",
			})
			return
		}
		if err := daemonv1.VerifyPeerIdentity(r.TLS.VerifiedChains[0][0], daemonv1.CPClientSPIFFE, x509.ExtKeyUsageClientAuth); err != nil {
			writeError(w, http.StatusForbidden, daemonv1.ErrorResponse{
				Code:    "UNAUTHORIZED",
				Message: "client identity rejected",
			})
			return
		}

		// Protocol version, sandbox ID, and Pod UID checks run before any state or filesystem access.
		if r.Header.Get(daemonv1.HeaderProtocol) != daemonv1.ProtocolVersion {
			writeError(w, http.StatusUpgradeRequired, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeProtocolVersionUnsupported,
				Message: "unsupported sandbox daemon protocol version",
				Details: map[string]any{"supportedVersions": []string{daemonv1.ProtocolVersion}},
			})
			return
		}
		if r.Header.Get(daemonv1.HeaderSandboxID) != s.sandboxID {
			writeError(w, http.StatusConflict, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInstanceMismatch,
				Message: "request sandbox ID does not match running instance",
			})
			return
		}
		if r.Header.Get(daemonv1.HeaderPodUID) != s.podUID {
			writeError(w, http.StatusConflict, daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodePodUIDMismatch,
				Message: "request Pod UID does not match running instance",
			})
			return
		}
		if !daemonv1.SanitizeTraceID(r.Header.Get(daemonv1.HeaderTraceID)) {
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
		writeError(w, http.StatusMethodNotAllowed, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeMethodNotAllowed,
			Message: "method not allowed",
		})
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
		writeError(w, http.StatusMethodNotAllowed, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeMethodNotAllowed,
			Message: "method not allowed",
		})
		return
	}
	writeJSON(w, http.StatusOK, s.state.Status())
}

func (s *Server) handleIdleFence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeMethodNotAllowed,
			Message: "method not allowed",
		})
		return
	}
	if !decodeOptionalEmptyJSON(w, r) {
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
		writeError(w, http.StatusMethodNotAllowed, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeMethodNotAllowed,
			Message: "method not allowed",
		})
		return
	}
	var req daemonv1.StopRequest
	if !decodeStrictJSON(w, r, &req) {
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

func decodeOptionalEmptyJSON(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeBodyError(w, err)
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	var obj struct{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "invalid request body",
		})
		return false
	}
	return true
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeBodyError(w, err)
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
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

func writeBodyError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "request body too large",
		})
		return
	}
	writeError(w, http.StatusBadRequest, daemonv1.ErrorResponse{
		Code:    daemonv1.ErrCodeInvalidArgument,
		Message: "failed to read request body",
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
