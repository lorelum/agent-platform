package main

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	"github.com/lorelum/agent-platform/internal/settings"
)

func configurePaseoLink(cfg *config.Config, kube *k8s.Client, accounts controlplane.PaseoAccountStore, env *environment.Service) (*controlplane.PaseoLink, *http.Server, error) {
	if cfg.PaseoLinkListen == "" {
		return nil, nil, nil
	}
	if kube == nil {
		return nil, nil, errors.New("central Paseo requires Kubernetes")
	}
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(cfg.PaseoLinkSecretsDir, name)) }
	signPEM, err := read("grant-private.pem")
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(signPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, nil, errors.New("missing PKCS#8 Paseo signing key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	private, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, nil, errors.New("Paseo signing key must be Ed25519")
	}
	ca, err := read("worker-ca.crt")
	if err != nil {
		return nil, nil, err
	}
	caKey, err := read("worker-ca.key")
	if err != nil {
		return nil, nil, err
	}
	clientCA, err := read("central-client-ca.crt")
	if err != nil {
		return nil, nil, err
	}
	if err := kube.ConfigurePaseoLink(ca, caKey, clientCA); err != nil {
		return nil, nil, err
	}
	maintenanceCA, err := read("maintenance-ca.crt")
	if err != nil {
		return nil, nil, err
	}
	if err := kube.ConfigurePaseoMaintenanceTrust(maintenanceCA); err != nil {
		return nil, nil, err
	}
	clients := x509.NewCertPool()
	if !clients.AppendCertsFromPEM(clientCA) {
		return nil, nil, errors.New("missing dedicated Paseo central client CA")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(cfg.PaseoLinkSecretsDir, "tls.crt"), filepath.Join(cfg.PaseoLinkSecretsDir, "tls.key"))
	if err != nil {
		return nil, nil, fmt.Errorf("load Paseo CP listener certificate: %w", err)
	}
	link, err := controlplane.NewPaseoLink(env, accounts, cfg.K8sNamespace, cfg.PaseoDomainSuffix, private, paseo.SessionTTL)
	if err != nil {
		return nil, nil, err
	}
	server := &http.Server{Handler: httpapi.NewPaseoInternalHandler(link), ReadTimeout: 6 * time.Second, ReadHeaderTimeout: 4 * time.Second,
		WriteTimeout: 6 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: clients, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}}
	listener, err := net.Listen("tcp", cfg.PaseoLinkListen)
	if err != nil {
		return nil, nil, fmt.Errorf("bind Paseo CP listener: %w", err)
	}
	go func() {
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("central Paseo listener stopped: %v", err)
		}
	}()
	return link, server, nil
}
