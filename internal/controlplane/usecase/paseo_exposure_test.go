package usecase_test

// Paseo projection advertises remote hostnames only for managed IDs with exposure enabled.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

func parseHostnames(t *testing.T, raw string) (hostnames []string, doc map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("派生结果不是合法 JSON: %v\n%s", err, raw)
	}
	daemon, ok := doc["daemon"].(map[string]any)
	if !ok {
		t.Fatal("派生结果缺 daemon 对象")
	}
	list, _ := daemon["hostnames"].([]any)
	for _, h := range list {
		if s, ok := h.(string); ok {
			hostnames = append(hostnames, s)
		}
	}
	return hostnames, doc
}

func TestProjectionDerivesPaseoHostnames(t *testing.T) {
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, func(d *usecase.CreatorDeps) {
		d.PaseoExposureEnabled = true
		d.PaseoDomainSuffix = "agent.internal.lorelum.com"
	})

	spec, _, _, err := creator.PrepareProjection(context.Background(), environment.Container{
		ID: "ctr-8ac18cbbc01a", Name: "m", Framework: "codex", Status: "running", CatalogSnapshotJSON: fixtureAcceptedCatalogJSON(t),
		K8sRefsJSON: fixtureTargetJSON(t),
	}, codexProjectionAgents())
	if err != nil {
		t.Fatal(err)
	}
	hostnames, _ := parseHostnames(t, spec.PaseoConfigJSON)
	found := false
	for _, h := range hostnames {
		if h == "ctr-8ac18cbbc01a.agent.internal.lorelum.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("projection missing derived hostname: %v", hostnames)
	}

	// Disabled exposure must not advertise a remotely reachable hostname.
	disabledCreator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, func(d *usecase.CreatorDeps) {
		d.PaseoExposureEnabled = false
		d.PaseoDomainSuffix = "agent.internal.lorelum.com"
	})
	spec2, _, _, err := disabledCreator.PrepareProjection(context.Background(), environment.Container{
		ID: "ctr-8ac18cbbc01a", Name: "m", Framework: "codex", Status: "running", CatalogSnapshotJSON: fixtureAcceptedCatalogJSON(t),
		K8sRefsJSON: fixtureTargetJSON(t),
	}, codexProjectionAgents())
	if err != nil {
		t.Fatal(err)
	}
	hostnames, _ = parseHostnames(t, spec2.PaseoConfigJSON)
	if len(hostnames) != 1 || hostnames[0] != "localhost" {
		t.Fatalf("disabled exposure advertised hostnames: %v", hostnames)
	}
}

func TestProjectionAdoptedNameKeepsPaseoConfig(t *testing.T) {
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, func(d *usecase.CreatorDeps) {
		d.PaseoExposureEnabled = true
		d.PaseoDomainSuffix = "agent.internal.lorelum.com"
	})
	spec, _, _, err := creator.PrepareProjection(context.Background(), environment.Container{
		ID: "codex-worker-1", Name: "legacy", Framework: "codex", Status: "running", CatalogSnapshotJSON: fixtureAcceptedCatalogJSON(t),
		K8sRefsJSON: fixtureTargetJSON(t),
	}, codexProjectionAgents())
	if err != nil {
		t.Fatal(err)
	}
	hostnames, _ := parseHostnames(t, spec.PaseoConfigJSON)
	if len(hostnames) != 1 || hostnames[0] != "localhost" {
		t.Fatalf("adopted name derived a remote hostname: %v", hostnames)
	}
}
