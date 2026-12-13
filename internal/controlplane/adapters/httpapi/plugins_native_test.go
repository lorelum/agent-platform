package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

// Opt-in real HTTP -> authenticated Manager TCP -> native worker operations.
// The ordinary suite skips it; image-smoke --http-test supplies the fixture.
func TestPluginsNativeHTTPChain(t *testing.T) {
	if os.Getenv("AP_PLUGINS_NATIVE") == "" {
		t.Skip("requires the isolated native Plugin smoke")
	}
	ctx := context.Background()
	token := rand.Text()
	server := newTestServer(t, token)
	store := fixtureStore(server)
	combination, err := store.GetResidentCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	combination.Agents["omp"] = environment.ResidentImage{Repository: "ghcr.io/example/omp-assets", Tag: "native-fixture"}
	refs, err := json.Marshal(environment.K8sRefs{Complete: true, Combination: &combination})
	if err != nil {
		t.Fatal(err)
	}
	if err := registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "plugins-native", Name: "plugins-native", Framework: "codex", Status: "running", ConfigJSON: "{}", K8sRefsJSON: string(refs)}); err != nil {
		t.Fatal(err)
	}
	fixture := k8stest.NewTokenFixture(t)
	ipcToken, err := fixture.Source.GetOrCreate(ctx, "plugins-native")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("IPC_TOKEN_FILE"), []byte(ipcToken), 0600); err != nil {
		t.Fatal(err)
	}
	manager := workerops.NewManager(server.logger, fixture.Source)
	defer manager.Unregister(ctx, "plugins-native")
	registerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = manager.Register(registerCtx, "plugins-native", "127.0.0.1:4600")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	service := plugins.New(manager, usecase.ContentFacts{Environment: server.lifecycle})
	service.ConfigureLibrary(store, nil)
	server.plugins = service
	path := "/v1/containers/plugins-native/plugins/"
	if response := doReq(t, server.Handler(), "GET", path+"codex", ""); response.Code != 401 {
		t.Fatalf("unauthenticated read: %d", response.Code)
	}
	for _, body := range []string{`{"action":"uninstall","target":"probe@codex353"}`, `{"action":"uninstall","target":"probe@codex353","confirmed":true,"command":"rejected"}`} {
		if response := doBodyReq(t, server.Handler(), "POST", path+"codex", token, body); response.Code != 400 {
			t.Fatalf("invalid request admitted: %d", response.Code)
		}
	}
	var hook plugins.Hook
	for _, agent := range []string{"codex", "omp"} {
		response := doReq(t, server.Handler(), "GET", path+agent, token)
		var inventory plugins.Inventory
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &inventory) != nil {
			t.Fatalf("native inventory unavailable: %s %d", agent, response.Code)
		}
		if inventory.Agent != agent || inventory.Scope != "user" || len(inventory.Plugins) != 1 || inventory.HookDiscovery != "succeeded" {
			t.Fatalf("incorrect native inventory for %s", agent)
		}
		// Persist a controlled local catalog; public Git discovery is exercised
		// separately. Prove saved-entry installation crosses the real HTTP/IPC boundary.
		source := plugins.LibrarySource{ID: agent + "-local-fixture", Agent: agent, URL: "https://github.com/ap353-fixture/" + agent + "-market", Name: agent + "353", Revision: 1, Plugins: []plugins.Entry{{ID: "probe@" + agent + "353", Name: "probe"}}}
		if _, err := store.SavePluginSource(ctx, source); err != nil {
			t.Fatal(err)
		}
		response = doBodyReq(t, server.Handler(), "POST", path+agent, token, `{"action":"uninstall","target":"probe@`+agent+`353","confirmed":true}`)
		var outcome plugins.Result
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &outcome) != nil || outcome.Status != "completed" {
			t.Fatalf("fixture uninstall failed: %s", response.Body.String())
		}
		response = doBodyReq(t, server.Handler(), "POST", path+agent+"/install", token, `{"sourceId":"`+source.ID+`","plugin":"probe","confirmed":true}`)
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &outcome) != nil || outcome.Status != "completed" || outcome.Persistence != "succeeded" {
			t.Fatalf("saved entry not durably installed: %s", response.Body.String())
		}
		if response = doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/probe?revision=1", token); response.Code != 204 {
			t.Fatalf("library removal failed: %d", response.Code)
		}
		response = doReq(t, server.Handler(), "GET", path+agent, token)
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &inventory) != nil || len(inventory.Plugins) != 1 || inventory.Plugins[0].ID != "probe@"+agent+"353" {
			t.Fatal("library removal changed native installation")
		}
		if agent == "codex" {
			if len(inventory.Hooks) != 1 {
				t.Fatal("expected controlled Codex Hook")
			}
			hook = inventory.Hooks[0]
		}
	}
	reviewBody, _ := json.Marshal(plugins.ReviewRequest{Key: hook.Key, CurrentHash: hook.CurrentHash})
	response := doBodyReq(t, server.Handler(), "POST", path+"codex/review", token, string(reviewBody))
	var review plugins.Review
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &review) != nil || review.Key != hook.Key || review.CurrentHash != hook.CurrentHash || !review.ContentComplete {
		t.Fatalf("exact native review unavailable: %d", response.Code)
	}
	for _, action := range []string{"untrust", "trust", "disable", "enable"} {
		body, _ := json.Marshal(plugins.Request{Action: action, Key: hook.Key, CurrentHash: hook.CurrentHash, Confirmed: true})
		response := doBodyReq(t, server.Handler(), "POST", path+"codex", token, string(body))
		var result plugins.Result
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Status != "completed" || result.Persistence != "succeeded" {
			t.Fatalf("native HTTP %s not durably confirmed: %d", action, response.Code)
		}
		if action == "disable" || action == "enable" {
			var inventory plugins.Inventory
			response = doReq(t, server.Handler(), "GET", path+"codex", token)
			if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &inventory) != nil || len(inventory.Hooks) != 1 {
				t.Fatal("native Hook inventory unavailable after toggle")
			}
			current := inventory.Hooks[0]
			if current.Key != hook.Key || current.CurrentHash != hook.CurrentHash || current.TrustStatus != "trusted" || current.Enabled == nil || *current.Enabled != (action == "enable") {
				t.Fatalf("native %s changed trust or another Hook: %+v", action, current)
			}
		}
	}
	body, _ := json.Marshal(plugins.Request{Action: "trust", Key: hook.Key, CurrentHash: hook.CurrentHash + "-stale", Confirmed: true})
	response = doBodyReq(t, server.Handler(), "POST", path+"codex", token, string(body))
	var result plugins.Result
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Status != "failed" || result.Reason != "native-hook-review-stale" {
		t.Fatalf("stale approval not rejected: %d", response.Code)
	}
	t.Log("authenticated HTTP -> saved library install/remove -> real native IPC/persistence; review/trust and stale/unconfirmed rejection")
}
