package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

const paseoAdmissionDir = "/etc/paseo-admission/"
const paseoAdmissionAddr = ":8091"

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

func paseoAdmissionTLS(root string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(root+"tls.crt", root+"tls.key")
	if err != nil {
		return nil, fmt.Errorf("load CP admission TLS key pair: %w", err)
	}
	ca, err := os.ReadFile(root + "ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read Central admission trust: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("load Central admission trust: %w", x509.ErrUnsupportedAlgorithm)
	}
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		Certificates:     []tls.Certificate{cert},
		ClientCAs:        roots,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: httpapi.VerifyPaseoCentral,
	}, nil
}

func startPaseoAdmission(cfg *config.Config, store *sqlite.Store, k8sClient *k8s.Client, lifecycle *environment.Service, runs *agentrun.Service, logger *slog.Logger) (*http.Server, error) {
	tlsConfig, err := paseoAdmissionTLS(paseoAdmissionDir)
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
