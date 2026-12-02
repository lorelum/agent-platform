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
const centralPaseoHostsEnv = "PASEO_LOGICAL_HOSTS"

var centralContainerID = regexp.MustCompile(`^ctr-[0-9a-f]{12}$`)

type centralPaseoConfig struct {
	WorkerCASecret     string                           `json:"workerCASecret"`
	ProbeSecret        string                           `json:"probeSecret"`
	OMPAssetsConfigMap string                           `json:"ompAssetsConfigMap,omitempty"`
	BridgeCandidate    *environment.ResidentCombination `json:"bridgeCandidate,omitempty"`
}

func parseCentralPaseo(raw string) (centralPaseoConfig, error) {
	var cfg centralPaseoConfig
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("%s is not a valid JSON configuration", centralPaseoEnv)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return cfg, fmt.Errorf("%s must contain one JSON object", centralPaseoEnv)
	}
	if cfg.WorkerCASecret == cfg.ProbeSecret || len(validation.IsDNS1123Subdomain(cfg.WorkerCASecret)) != 0 || len(validation.IsDNS1123Subdomain(cfg.ProbeSecret)) != 0 {
		return cfg, fmt.Errorf("%s requires distinct Secret references", centralPaseoEnv)
	}
	if cfg.OMPAssetsConfigMap != "" && len(validation.IsDNS1123Subdomain(cfg.OMPAssetsConfigMap)) != 0 {
		return cfg, fmt.Errorf("%s has an invalid ompAssetsConfigMap", centralPaseoEnv)
	}
	if candidate := cfg.BridgeCandidate; candidate != nil {
		if !candidate.Base.IsBridge() {
			return cfg, fmt.Errorf("%s bridgeCandidate requires a resident bridge base image", centralPaseoEnv)
		}
		if err := candidate.Validate(); err != nil {
			return cfg, fmt.Errorf("invalid %s bridgeCandidate: %w", centralPaseoEnv, err)
		}
		for agent, asset := range candidate.Agents {
			if asset.Repository != "ghcr.io/lorelum/agent-platform/"+agent+"-assets" {
				return cfg, fmt.Errorf("%s bridgeCandidate must use the released %s assets repository", centralPaseoEnv, agent)
			}
		}
	}
	return cfg, nil
}

// Read only the fields AP uses from the same logical Host entries as Central.
func readCentralWorkerHosts(raw, suffix string) (map[string]string, error) {
	var entries []struct {
		Host       string `json:"host"`
		ServerID   string `json:"serverId"`
		TargetFile string `json:"workerBridgeTargetFile"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("%s must contain the Central Host entries", centralPaseoHostsEnv)
	}
	hosts := make(map[string]string, len(entries))
	for i, entry := range entries {
		if entry.TargetFile == "" {
			continue
		}
		id, ok := strings.CutSuffix(entry.Host, "."+suffix)
		if !ok || !centralContainerID.MatchString(id) || entry.ServerID == "" || strings.IndexFunc(entry.ServerID, unicode.IsSpace) >= 0 ||
			entry.TargetFile != "/etc/paseo-central/targets/"+id+".json" {
			return nil, fmt.Errorf("%s has an invalid Worker binding at index %d", centralPaseoHostsEnv, i)
		}
		if _, exists := hosts[id]; exists {
			return nil, fmt.Errorf("%s has a duplicate Worker binding at index %d", centralPaseoHostsEnv, i)
		}
		hosts[id] = entry.ServerID
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%s requires at least one projected Worker target", centralPaseoHostsEnv)
	}
	return hosts, nil
}

func configureCentralPaseo(ctx context.Context, cfg *config.Config, raw, logicalHosts string, k8sClient *k8s.Client, ipc *workerops.Manager, lifecycle *environment.Service, app *agentconfig.Application, creator *controlplane.Creator) error {
	if raw == "" {
		return nil
	}
	if !cfg.PaseoExposureEnabled || k8sClient == nil || ipc == nil {
		return fmt.Errorf("%s requires Kubernetes, WorkerOps and Paseo exposure", centralPaseoEnv)
	}
	central, err := parseCentralPaseo(raw)
	if err != nil {
		return err
	}
	hosts, err := readCentralWorkerHosts(logicalHosts, cfg.PaseoDomainSuffix)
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
		if _, ok := hosts[containerID]; !ok {
			return environment.BridgeWorker{}, fmt.Errorf("bridge Worker has no Central Host binding: %w", environment.ErrInvalidSpec)
		}
		var worker environment.BridgeWorker
		if _, needsOMP := accepted.Agents["omp"]; needsOMP {
			if central.OMPAssetsConfigMap == "" {
				return worker, fmt.Errorf("Central Host requires a versioned OMP assets ConfigMap: %w", environment.ErrInvalidSpec)
			}
			worker.OMPAssetsConfigMap = central.OMPAssetsConfigMap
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
		before, hadRuntime := ipc.Snapshot(containerID)
		uid, revision, err := lifecycle.VerifiedBridgeWorker(ctx, containerID)
		if err != nil {
			return target, true, err
		}
		if uid == "" {
			return target, false, nil
		}
		if !hadRuntime || before.State != workerops.StateHealthy || before.RuntimeInstanceID == "" {
			return target, true, fmt.Errorf("Central WorkerOps identity unavailable: %w", apperr.ErrConflict)
		}
		after, exists := ipc.Snapshot(containerID)
		if !exists || after.State != workerops.StateHealthy || uid != before.PodUID || uid != after.PodUID || before.RuntimeInstanceID != after.RuntimeInstanceID {
			return target, true, fmt.Errorf("Central WorkerOps identity changed: %w", apperr.ErrConflict)
		}
		return agentconfig.CentralCatalogTarget{ServerID: hosts[containerID], PodUID: uid, Revision: revision, RuntimeInstanceID: after.RuntimeInstanceID}, true, nil
	}, codex.NewCatalogReloader(ipc), paseocentral.NewCatalogClient(cfg.PaseoDomainSuffix, k8sClient.ReadPaseoPassword))
	return nil
}
