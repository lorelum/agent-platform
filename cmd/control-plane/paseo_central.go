package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/paseocentral"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/settings"
	"k8s.io/apimachinery/pkg/util/validation"
)

const centralPaseoEnv = "CONTROL_PLANE_PASEO_CENTRAL"

var centralContainerID = regexp.MustCompile(`^ctr-[0-9a-f]{12}$`)

type centralPaseoHost struct {
	ContainerID        string `json:"containerId"`
	ServerID           string `json:"serverId"`
	OMPAssetsConfigMap string `json:"ompAssetsConfigMap,omitempty"`
}

type centralPaseoConfig struct {
	WorkerCASecret  string                           `json:"workerCASecret"`
	ProbeSecret     string                           `json:"probeSecret"`
	Hosts           []centralPaseoHost               `json:"hosts"`
	BridgeCandidate *environment.ResidentCombination `json:"bridgeCandidate,omitempty"`
}

func parseCentralPaseo(raw string) (centralPaseoConfig, map[string]centralPaseoHost, error) {
	var cfg centralPaseoConfig
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, nil, fmt.Errorf("%s is not a valid JSON configuration", centralPaseoEnv)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return cfg, nil, fmt.Errorf("%s must contain one JSON object", centralPaseoEnv)
	}
	if cfg.WorkerCASecret == cfg.ProbeSecret || len(validation.IsDNS1123Subdomain(cfg.WorkerCASecret)) != 0 || len(validation.IsDNS1123Subdomain(cfg.ProbeSecret)) != 0 || len(cfg.Hosts) == 0 {
		return cfg, nil, fmt.Errorf("%s requires distinct Secret references and at least one Host", centralPaseoEnv)
	}
	if candidate := cfg.BridgeCandidate; candidate != nil {
		if !candidate.Base.IsBridge() {
			return cfg, nil, fmt.Errorf("%s bridgeCandidate requires a resident bridge base image", centralPaseoEnv)
		}
		if err := candidate.Validate(); err != nil {
			return cfg, nil, fmt.Errorf("invalid %s bridgeCandidate: %w", centralPaseoEnv, err)
		}
		for agent, asset := range candidate.Agents {
			if asset.Repository != "ghcr.io/lorelum/agent-platform/"+agent+"-assets" {
				return cfg, nil, fmt.Errorf("%s bridgeCandidate must use the released %s assets repository", centralPaseoEnv, agent)
			}
		}
	}
	hosts := make(map[string]centralPaseoHost, len(cfg.Hosts))
	servers := make(map[string]bool, len(cfg.Hosts))
	for i, host := range cfg.Hosts {
		if !centralContainerID.MatchString(host.ContainerID) || host.ServerID == "" || strings.IndexFunc(host.ServerID, unicode.IsSpace) >= 0 ||
			(host.OMPAssetsConfigMap != "" && len(validation.IsDNS1123Subdomain(host.OMPAssetsConfigMap)) != 0) {
			return cfg, nil, fmt.Errorf("%s has invalid Host at index %d", centralPaseoEnv, i)
		}
		if _, exists := hosts[host.ContainerID]; exists || servers[host.ServerID] {
			return cfg, nil, fmt.Errorf("%s has duplicate containerId or serverId at index %d", centralPaseoEnv, i)
		}
		hosts[host.ContainerID] = host
		servers[host.ServerID] = true
	}
	return cfg, hosts, nil
}

func configureCentralPaseo(ctx context.Context, cfg *config.Config, raw string, k8sClient *k8s.Client, ipc *workerops.Manager, lifecycle *environment.Service, app *agentconfig.Application, creator *controlplane.Creator) error {
	if raw == "" {
		return nil
	}
	if !cfg.PaseoExposureEnabled || k8sClient == nil || ipc == nil {
		return fmt.Errorf("%s requires Kubernetes, WorkerOps and Paseo exposure", centralPaseoEnv)
	}
	central, hosts, err := parseCentralPaseo(raw)
	if err != nil {
		return err
	}
	trustCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := k8sClient.ConfigureWorkerBridge(trustCtx, k8s.WorkerBridgeTLSRefs{
		WorkerCASecret: central.WorkerCASecret,
		ProbeSecret:    central.ProbeSecret,
	}); err != nil {
		return fmt.Errorf("configure Central Worker trust: %w", err)
	}
	if err := lifecycle.SetWorkerBridge(func(containerID string, accepted environment.ResidentCombination) (environment.BridgeWorker, error) {
		host, ok := hosts[containerID]
		if !ok {
			return environment.BridgeWorker{}, fmt.Errorf("bridge Worker has no Central Host binding: %w", environment.ErrInvalidSpec)
		}
		var worker environment.BridgeWorker
		if _, needsOMP := accepted.Agents["omp"]; needsOMP {
			if host.OMPAssetsConfigMap == "" {
				return worker, fmt.Errorf("Central Host requires a versioned OMP assets ConfigMap: %w", environment.ErrInvalidSpec)
			}
			worker.OMPAssetsConfigMap = host.OMPAssetsConfigMap
		}
		return worker, nil
	}); err != nil {
		return fmt.Errorf("configure Central Worker lifecycle: %w", err)
	}
	creator.SetBridgeCandidate(func(id string) *environment.ResidentCombination {
		if _, ok := hosts[id]; ok {
			return central.BridgeCandidate
		}
		return nil
	})
	app.ConfigureCentralCatalog(func(ctx context.Context, containerID string) (agentconfig.CentralCatalogTarget, bool, error) {
		var target agentconfig.CentralCatalogTarget
		host, ok := hosts[containerID]
		if !ok {
			return target, false, nil
		}
		before, exists := ipc.Snapshot(containerID)
		if !exists || before.State != workerops.StateHealthy || before.RuntimeInstanceID == "" || before.PodUID == "" {
			return target, true, fmt.Errorf("Central WorkerOps identity unavailable: %w", apperr.ErrConflict)
		}
		uid, revision, err := lifecycle.VerifiedBridgeWorker(ctx, containerID)
		if err != nil {
			return target, true, err
		}
		after, exists := ipc.Snapshot(containerID)
		if !exists || after.State != workerops.StateHealthy || uid != before.PodUID || uid != after.PodUID || before.RuntimeInstanceID != after.RuntimeInstanceID {
			return target, true, fmt.Errorf("Central WorkerOps identity changed: %w", apperr.ErrConflict)
		}
		return agentconfig.CentralCatalogTarget{ServerID: host.ServerID, PodUID: uid, Revision: revision, RuntimeInstanceID: after.RuntimeInstanceID}, true, nil
	}, codex.NewCatalogReloader(ipc), paseocentral.NewCatalogClient(cfg.PaseoDomainSuffix, k8sClient.ReadPaseoPassword))
	return nil
}
