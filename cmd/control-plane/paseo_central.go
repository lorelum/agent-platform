package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

const (
	paseoAdmissionDir          = "/etc/paseo-admission/"
	paseoAdmissionAddr         = ":8091"
	paseoAdmissionServiceDNS   = "control-plane"
	admissionReloadWarnBackoff = 30 * time.Second
)

func configureCentralPaseo(ctx context.Context, cfg *config.Config, k8sClient *k8s.Client, lifecycle *environment.Service) error {
	if !cfg.PaseoExposureEnabled {
		return nil
	}
	trustCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := k8sClient.ConfigureWorkerBridge(trustCtx, k8s.WorkerBridgeTLSRefs{
		WorkerCASecret: "paseo-worker-ca",
		ProbeSecret:    "paseo-worker-probe",
	}); err != nil {
		return fmt.Errorf("configure resident Worker trust: %w", err)
	}
	workerOpsURL := "wss://" + net.JoinHostPort("paseo-central."+cfg.K8sNamespace+".svc", "6767") + "/ws"
	workerOpsTLSName := "paseo-workerops." + cfg.PaseoDomainSuffix
	return lifecycle.SetWorkerBridge(func(id string, _ environment.ResidentCombination) (environment.BridgeWorker, error) {
		return environment.BridgeWorker{
			WorkerURL:           workerOpsURL,
			WorkerHost:          id + "." + cfg.PaseoDomainSuffix,
			WorkerTLSServerName: workerOpsTLSName,
		}, nil
	})
}

type admissionCertLoader struct {
	certPath   string
	keyPath    string
	roots      *x509.CertPool
	serviceDNS string
	logger     *slog.Logger
	now        func() time.Time

	mu           sync.Mutex
	current      *tls.Certificate
	currentChain []*x509.Certificate
	certPEM      []byte
	keyPEM       []byte
	lastWarnKey  string
	lastWarnAt   time.Time
}

func newAdmissionCertLoader(root, namespace string, logger *slog.Logger, now func() time.Time) (*admissionCertLoader, error) {
	if logger == nil {
		logger = slog.Default()
	}
	caPEM, err := os.ReadFile(filepath.Join(root, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read Central admission trust: %w", err)
	}
	roots, err := parseAdmissionRoots(caPEM)
	if err != nil {
		return nil, fmt.Errorf("load Central admission trust: %w", err)
	}
	certPath := filepath.Join(root, "tls.crt")
	keyPath := filepath.Join(root, "tls.key")
	certPEM, keyPEM, err := readCertKeyPairFiles(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load CP admission TLS key pair: %w", err)
	}
	pair, chain, err := validateAdmissionCert(certPEM, keyPEM, roots, now())
	if err != nil {
		return nil, fmt.Errorf("load CP admission TLS key pair: %w", err)
	}
	// Self-hosted Central uses the short name even when aliases are present.
	// Pin the chosen identity across reloads, independently of client SNI.
	serviceDNS := paseoAdmissionServiceDNS
	if pair.Leaf.VerifyHostname(serviceDNS) != nil {
		serviceDNS += "." + namespace + ".svc.cluster.local"
		if err := pair.Leaf.VerifyHostname(serviceDNS); err != nil {
			return nil, fmt.Errorf("verify CP admission service DNS: %w", err)
		}
	}
	return &admissionCertLoader{
		certPath:     certPath,
		keyPath:      keyPath,
		roots:        roots,
		serviceDNS:   serviceDNS,
		logger:       logger,
		now:          now,
		current:      pair,
		currentChain: chain,
		certPEM:      certPEM,
		keyPEM:       keyPEM,
	}, nil
}

func (l *admissionCertLoader) getCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	certPEM, keyPEM, readErr := readCertKeyPairFiles(l.certPath, l.keyPath)
	if readErr == nil && l.current != nil && bytes.Equal(certPEM, l.certPEM) && bytes.Equal(keyPEM, l.keyPEM) {
		if chainValidAt(l.currentChain, now) {
			return l.current, nil
		}
		err := errors.New("CP admission TLS certificate expired")
		l.warnReloadFailure(now, err, false)
		return nil, err
	}

	var reloadErr error
	if readErr != nil {
		reloadErr = readErr
	} else {
		pair, chain, err := validateAdmissionCert(certPEM, keyPEM, l.roots, now)
		if err == nil {
			err = pair.Leaf.VerifyHostname(l.serviceDNS)
		}
		if err == nil {
			l.current = pair
			l.currentChain = chain
			l.certPEM = certPEM
			l.keyPEM = keyPEM
			l.lastWarnKey = ""
			l.lastWarnAt = time.Time{}
			return pair, nil
		}
		reloadErr = err
	}

	if l.current != nil && chainValidAt(l.currentChain, now) {
		l.warnReloadFailure(now, reloadErr, true)
		return l.current, nil
	}
	l.warnReloadFailure(now, reloadErr, false)
	return nil, fmt.Errorf("no valid CP admission TLS certificate: %w", reloadErr)
}

func (l *admissionCertLoader) warnReloadFailure(now time.Time, err error, keepingCurrent bool) {
	key := fmt.Sprintf("%t:%s", keepingCurrent, err.Error())
	if key == l.lastWarnKey && now.Sub(l.lastWarnAt) < admissionReloadWarnBackoff {
		return
	}
	l.lastWarnKey = key
	l.lastWarnAt = now
	if keepingCurrent {
		l.logger.Warn("CP admission TLS reload failed; keeping current valid certificate", "err", err)
		return
	}
	l.logger.Warn("CP admission TLS certificate unavailable; rejecting new handshakes", "err", err)
}

func readCertKeyPairFiles(certPath, keyPath string) ([]byte, []byte, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read tls.crt: %w", err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read tls.key: %w", err)
	}
	return certPEM, keyPEM, nil
}

func parseAdmissionRoots(pemBytes []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	count := 0
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("unexpected PEM block %q: %w", block.Type, x509.ErrUnsupportedAlgorithm)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if !cert.IsCA {
			return nil, errors.New("admission trust root certificate is not a CA")
		}
		pool.AddCert(cert)
		count++
	}
	if count == 0 {
		return nil, x509.ErrUnsupportedAlgorithm
	}
	return pool, nil
}

func validateAdmissionCert(certPEM, keyPEM []byte, roots *x509.CertPool, now time.Time) (*tls.Certificate, []*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, err
	}
	if len(pair.Certificate) == 0 {
		return nil, nil, errors.New("empty TLS certificate chain")
	}
	chain := make([]*x509.Certificate, len(pair.Certificate))
	for i, raw := range pair.Certificate {
		parsed, err := x509.ParseCertificate(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse certificate %d: %w", i, err)
		}
		chain[i] = parsed
	}
	leaf := chain[0]
	pair.Leaf = leaf
	if leaf.IsCA {
		return nil, nil, errors.New("server leaf certificate must not be a CA")
	}
	if !chainValidAt(chain, now) {
		return nil, nil, errors.New("certificate chain is expired or not yet valid")
	}
	if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return nil, nil, errors.New("server leaf certificate missing serverAuth extended key usage")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return nil, nil, errors.New("server leaf certificate missing digitalSignature key usage")
	}
	var intermediates *x509.CertPool
	if len(chain) > 1 {
		intermediates = x509.NewCertPool()
		for _, cert := range chain[1:] {
			if !cert.IsCA {
				return nil, nil, errors.New("certificate chain contains non-CA issuer")
			}
			if cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
				return nil, nil, errors.New("certificate chain CA missing certSign key usage")
			}
			intermediates.AddCert(cert)
		}
	}
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("verify server certificate: %w", err)
	}
	if !chainFullyVerified(chains, chain[1:]) {
		return nil, nil, errors.New("certificate chain contains unverified certificates")
	}
	return &pair, chain, nil
}

func chainValidAt(chain []*x509.Certificate, now time.Time) bool {
	if len(chain) == 0 {
		return false
	}
	for _, cert := range chain {
		if now.Before(cert.NotBefore) || !cert.NotAfter.After(now) {
			return false
		}
	}
	return true
}

func chainFullyVerified(chains [][]*x509.Certificate, extras []*x509.Certificate) bool {
	for _, extra := range extras {
		found := false
		for _, verified := range chains {
			for _, cert := range verified[1:] {
				if bytes.Equal(cert.Raw, extra.Raw) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func paseoAdmissionTLS(root, namespace string, logger *slog.Logger) (*tls.Config, error) {
	return paseoAdmissionTLSWithClock(root, namespace, logger, time.Now)
}

func paseoAdmissionTLSWithClock(root, namespace string, logger *slog.Logger, now func() time.Time) (*tls.Config, error) {
	loader, err := newAdmissionCertLoader(root, namespace, logger, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		GetCertificate:         loader.getCertificate,
		ClientCAs:              loader.roots,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		VerifyConnection:       httpapi.VerifyPaseoCentral,
		SessionTicketsDisabled: true,
		Time:                   now,
	}, nil
}

func startPaseoAdmission(cfg *config.Config, store *sqlite.Store, k8sClient *k8s.Client, lifecycle *environment.Service, runs *agentrun.Service, logger *slog.Logger) (*http.Server, error) {
	tlsConfig, err := paseoAdmissionTLS(paseoAdmissionDir, cfg.K8sNamespace, logger)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	admission, err := usecase.NewPaseoAdmission(ctx, lifecycle, store, k8sClient, cfg.PaseoDomainSuffix, cfg.K8sNamespace)
	if err != nil {
		return nil, err
	}
	admission.SetAgentConversations(runs)
	ln, err := net.Listen("tcp", paseoAdmissionAddr)
	if err != nil {
		return nil, fmt.Errorf("bind private Paseo admission listener: %w", err)
	}
	server := &http.Server{
		TLSConfig:         tlsConfig,
		Handler:           httpapi.NewPaseoAdmissionHandler(admission),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      12 * time.Second,
		IdleTimeout:       30 * time.Second,
		// Request and TLS logs must never include credential-bearing payloads.
	}
	go func() {
		if err := server.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
			logger.Error("Paseo admission listener stopped", "err", err)
		}
	}()
	return server, nil
}
