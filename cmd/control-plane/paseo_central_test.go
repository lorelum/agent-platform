package main

import (
	"context"
	"testing"

	"github.com/lorelum/agent-platform/internal/settings"
)

func TestCentralPaseoHostInventory(t *testing.T) {
	const cfg = `{"workerCASecret":"worker-ca","probeSecret":"bridge-probe","ompAssetsConfigMap":"omp-assets-v1"}`
	const suffix = "agent.internal.example"
	const worker = `{"host":"ctr-00000000000a.agent.internal.example","serverId":"srv_a","passwordEnv":"WORKER_A_PASSWORD","workerBridgeTargetFile":"/etc/paseo-central/targets/ctr-00000000000a.json"}`
	const recordOnly = `{"host":"ctr-00000000000b.agent.internal.example","serverId":"srv_b","passwordEnv":"WORKER_B_PASSWORD"}`
	hosts, err := readCentralWorkerHosts("["+worker+","+recordOnly+"]", suffix)
	if err != nil || hosts["ctr-00000000000a"] != "srv_a" || len(hosts) != 1 {
		t.Fatalf("wrong Worker bindings from Central Host registration: %v, %v", hosts, err)
	}
	if _, err := readCentralWorkerHosts("["+worker+"]", "different.internal.example"); err == nil {
		t.Fatal("a Worker for a different ingress was accepted")
	}
	if _, err := parseCentralPaseo(`{"workerCASecret":"worker-ca","probeSecret":"bridge-probe","hosts":[]}`); err == nil {
		t.Fatal("duplicate AP Host inventory was accepted")
	}
	if err := configureCentralPaseo(context.Background(), &config.Config{}, cfg, "["+worker+"]", nil, nil, nil, nil, nil); err == nil {
		t.Fatal("Central configuration without Kubernetes and WorkerOps was accepted")
	}
}
