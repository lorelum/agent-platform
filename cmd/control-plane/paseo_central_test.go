package main

import (
	"context"
	"testing"

	"github.com/lorelum/agent-platform/internal/settings"
)

func TestCentralPaseoHostInventory(t *testing.T) {
	const prefix = `{"workerCASecret":"worker-ca","probeSecret":"bridge-probe","hosts":[`
	const first = `{"containerId":"ctr-00000000000a","serverId":"srv_a"}`
	const second = `{"containerId":"ctr-00000000000b","serverId":"srv_b","ompAssetsConfigMap":"omp-assets-v1"}`
	cfg, hosts, err := parseCentralPaseo(prefix + first + "," + second + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerCASecret != "worker-ca" || cfg.ProbeSecret != "bridge-probe" || hosts["ctr-00000000000a"].ServerID != "srv_a" ||
		hosts["ctr-00000000000b"].ServerID != "srv_b" || hosts["ctr-00000000000b"].OMPAssetsConfigMap != "omp-assets-v1" {
		t.Fatal("Host identity or asset was selected from the wrong entry")
	}
	for _, input := range []string{
		prefix + first + "," + first + `]}`,
		prefix + first + `,{"containerId":"ctr-00000000000b","serverId":"srv_a"}]}`,
		prefix + `{"containerId":"other.example.org","serverId":"srv_b"}]}`,
		prefix + first + `]}{}`,
	} {
		if _, _, err := parseCentralPaseo(input); err == nil {
			t.Fatal("ambiguous or invalid Host inventory was accepted")
		}
	}
	if err := configureCentralPaseo(context.Background(), &config.Config{}, prefix+first+`]}`, nil, nil, nil, nil, nil); err == nil {
		t.Fatal("Central configuration without Kubernetes and WorkerOps was accepted")
	}
}
