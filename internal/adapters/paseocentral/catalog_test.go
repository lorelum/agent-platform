package paseocentral

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	settings "github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	workerA      = "ctr-00000000000a"
	workerB      = "ctr-00000000000b"
	serverA      = "paseo-origin-a"
	serverB      = "paseo-origin-b"
	fixtureNS    = "agents"
	fixtureHost  = workerB + ".paseo.test"
	profileID    = "prof-fixture"
	profileModel = "fixture-model"
)

type ipcCallFunc func(context.Context, string, string, any) (json.RawMessage, error)

func (f ipcCallFunc) Call(ctx context.Context, id, method string, params any) (json.RawMessage, error) {
	return f(ctx, id, method, params)
}

func TestCentralCatalogActivationHTTP(t *testing.T) {
	const (
		list   = "fetch_agents_request"
		fetch  = "fetch_agent_request"
		dir    = "refresh_providers_snapshot_request"
		models = "list_provider_models_request"
		reload = "refresh_agent_request"
	)
	for _, tc := range []struct {
		name, status, file, discovery, session, reason string
		wantRPC                                        []string
	}{
		{"only-B", "activated", "succeeded", "succeeded", "succeeded", "", []string{list, list, dir, models, dir, models, list, list, fetch, reload}},
		{"server-id-mismatch", "failed", "succeeded", "failed", "", "server-id-mismatch", nil},
		{"standalone-route-with-original-id", "failed", "succeeded", "failed", "", "not-central-worker-host", nil},
		{"hash-mismatch", "unknown", "unknown", "skipped", "", "projection-unconfirmed", nil},
		{"busy-on-native-recheck", "partial", "succeeded", "succeeded", "skipped", "busy-or-pending-work", []string{list, dir, models, list, fetch, reload}},
		{"directory-visible-no-live-runtime", "partial", "succeeded", "succeeded", "skipped", "runtime-ineligible", []string{list, dir, models}},
		{"zero-sessions", "activated", "succeeded", "succeeded", "", "", []string{list, dir, models}},
		{"native-model-missing", "failed", "succeeded", "succeeded", "skipped", "directory-unconfirmed", []string{list, dir, models}},
		{"pod-replaced-after-rpc", "unknown", "succeeded", "unknown", "unknown", "worker-generation-unconfirmed", []string{list, dir, models, list, fetch, reload}},
		{"lost-ack", "unknown", "succeeded", "succeeded", "unknown", "central-response-unconfirmed", []string{list, dir, models, list, fetch, reload}},
		{"switching", "failed", "", "", "", "Central catalog target unavailable", nil},
		{"legacy", "activated", "succeeded", "succeeded", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "catalog.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			users, err := accounts.New(store)
			if err != nil {
				t.Fatal(err)
			}
			owner, err := users.Initialize(ctx, "operator", rand.Text())
			if err != nil {
				t.Fatal(err)
			}
			ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: owner.ID, OwnerID: owner.ID})
			if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: profileID, Framework: "codex", Name: "fixture", DataJSON: `{"entries":[{"displayName":"Fixture","model":"fixture-model","contextWindow":123,"reasoningLevels":["low"]}]}`}); err != nil {
				t.Fatal(err)
			}
			cs := fake.NewClientset()
			operator, err := k8s.NewClientWithClientset(cs, fixtureNS)
			if err != nil {
				t.Fatal(err)
			}
			cfg := &settings.Config{K8sNamespace: fixtureNS, APIToken: rand.Text(), PaseoDomainSuffix: "paseo.test"}
			env := environment.NewService(store, operator, nil, nil, cfg, nil)
			var calls, sockets atomic.Int32
			target := workerB
			method := "agent/verify-codex-catalog-projection"
			if tc.name == "legacy" {
				target, method = workerA, "agent/refresh-codex-catalog"
			}
			ipc := codex.NewCatalogReloader(ipcCallFunc(func(ctx context.Context, id, requestedMethod string, params any) (json.RawMessage, error) {
				calls.Add(1)
				if id != target || requestedMethod != method {
					t.Errorf("unexpected IPC target/method %s %s", id, requestedMethod)
					return nil, errors.New("unexpected IPC")
				}
				if saved, err := store.GetContainer(ctx, id); err != nil || saved.CatalogProfileID != profileID {
					t.Errorf("DB did not retain the accepted profile before IPC: %v", err)
				}
				sha := agentconfig.HashOMPContent([]byte(readCatalogCM(t, ctx, cs, id)))
				if params.(map[string]any)["catalogSHA256"] != sha {
					t.Error("IPC digest does not match delivered ConfigMap")
				}
				if tc.name == "hash-mismatch" {
					sha = strings.Repeat("0", 64)
				}
				if tc.name == "legacy" {
					return json.Marshal(codex.CatalogActivation{CatalogSHA256: sha, File: succeeded(), Discovery: succeeded(), Directories: []codex.DirectoryActivation{{CWD: "/workspace", ActivationOutcome: succeeded()}}, Sessions: []codex.SessionActivation{}})
				}
				return json.Marshal(codex.CatalogProjection{CatalogSHA256: sha, File: succeeded(), ModelIDs: []string{profileModel}})
			}))
			app := agentconfig.NewApplication(store, nil, env, ipc, nil)
			creator := controlplane.NewCreator(store, env, app, 2)
			seedResident(t, ctx, store, creator, operator, cs, workerA, owner.ID)
			seedResident(t, ctx, store, creator, operator, cs, workerB, owner.ID)
			untargeted := workerA
			if target == workerA {
				untargeted = workerB
			}
			otherCatalog := readCatalogCM(t, ctx, cs, untargeted)
			password, err := operator.ReadPaseoPassword(ctx, workerB)
			if err != nil {
				t.Fatal(err)
			}
			observedRequests := make(chan []string, 4)
			central := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				sockets.Add(1)
				if req.Host != fixtureHost || req.URL.RequestURI() != "/ws" || req.TLS == nil {
					t.Errorf("unexpected Host or route %s %s", req.Host, req.URL.RequestURI())
				}
				serveCentralFixture(t, w, req, tc.name, password, observedRequests, func() {
					pod, err := cs.CoreV1().Pods(fixtureNS).Get(req.Context(), workerB+"-pod", metav1.GetOptions{})
					if err == nil {
						pod.UID = "replacement-pod"
						_, err = cs.CoreV1().Pods(fixtureNS).Update(req.Context(), pod, metav1.UpdateOptions{})
					}
					if err != nil {
						t.Errorf("replace fixture Pod: %v", err)
					}
				})
			}))
			defer central.Close()
			client := NewCatalogClient(cfg.PaseoDomainSuffix, operator.ReadPaseoPassword)
			// Route test DNS to loopback while retaining TLS certificate verification.
			tr := central.Client().Transport.(*http.Transport).Clone()
			defer tr.CloseIdleConnections()
			tr.Proxy = nil
			tr.TLSClientConfig.ServerName = "example.com" // httptest's certificate SAN.
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != fixtureHost+":443" {
					return nil, errors.New("unexpected WS destination " + addr)
				}
				return (&net.Dialer{}).DialContext(ctx, network, central.Listener.Addr().String())
			}
			client.httpClient.Transport = tr
			app.ConfigureCentralCatalog(func(ctx context.Context, id string) (agentconfig.CentralCatalogTarget, bool, error) {
				if id != workerB {
					return agentconfig.CentralCatalogTarget{}, false, nil
				}
				if tc.name == "switching" {
					return agentconfig.CentralCatalogTarget{}, true, errors.New("route switching")
				}
				// Simulate healthy IPC still claiming the original Pod after a replacement.
				uid := id + "-uid"
				obs, err := env.ObserveResident(ctx, id, uid, true)
				if err != nil || obs.State != "complete" || obs.ReadyPods != 1 || !obs.RuntimeMatches {
					return agentconfig.CentralCatalogTarget{}, true, errors.New("fixture generation unavailable")
				}
				return agentconfig.CentralCatalogTarget{ServerID: serverB, PodUID: uid, Revision: obs.Revision, RuntimeInstanceID: id + "-ipc"}, true, nil
			}, ipc, client)

			api := httpapi.NewServerWithCreator(cfg, httpapi.Repositories{Containers: store, Catalog: store}, nil, nil, creator, env, nil, nil, nil, nil, app)
			api.SetAccounts(users)
			cs.ClearActions()
			out := activateViaHTTP(t, api.Handler(), cfg.APIToken, target)
			if out.Status != tc.status {
				t.Fatalf("activation status: %+v, result %+v", out, out.Result)
			}
			if tc.file == "" {
				if out.Result != nil || !strings.Contains(out.FailedReason, tc.reason) || readCatalogCM(t, ctx, cs, target) != codex.DefaultConfig().ModelCatalogJSON {
					t.Fatalf("unavailable binding must stop before delivery: %+v", out)
				}
			} else {
				if out.Result == nil || out.Result.File.Status != tc.file || out.Result.Discovery.Status != tc.discovery ||
					!strings.Contains(readCatalogCM(t, ctx, cs, target), `"slug":"fixture-model"`) {
					t.Fatalf("wrong delivery evidence: %+v", out.Result)
				}
				if tc.session != "" {
					if len(out.Result.Sessions) != 1 || out.Result.Sessions[0].AgentID != "B-idle" || out.Result.Sessions[0].Status != tc.session || out.Result.Sessions[0].Reason != tc.reason {
						t.Fatalf("wrong session evidence: %+v", out.Result.Sessions)
					}
				} else if len(out.Result.Sessions) != 0 || tc.reason != "" && out.Result.Discovery.Reason != tc.reason && out.Result.File.Reason != tc.reason {
					t.Fatalf("unexpected operation evidence: %+v", out.Result)
				}
				if len(tc.wantRPC) != 0 {
					want := "succeeded"
					if tc.name == "native-model-missing" {
						want = "failed"
					}
					if len(out.Result.Directories) == 0 || out.Result.Directories[0].CWD != "/workspace" || out.Result.Directories[0].Status != want {
						t.Fatalf("incorrect directory evidence: %+v", out.Result.Directories)
					}
				}
			}
			wantCalls := int32(1)
			if tc.name == "switching" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("unexpected IPC calls: %d", calls.Load())
			}
			switch tc.name {
			case "legacy", "hash-mismatch", "switching":
				if sockets.Load() != 0 {
					t.Fatal("activation dialed Central before verifying its applicability and file")
				}
			default:
				select {
				case got := <-observedRequests:
					if !reflect.DeepEqual(got, tc.wantRPC) || sockets.Load() != 1 {
						t.Fatalf("Central RPCs %v, want %v, socket count %d", got, tc.wantRPC, sockets.Load())
					}
				case <-time.After(3 * time.Second):
					t.Fatal("activation did not close its Central connection")
				}
			}
			for _, action := range cs.Actions() {
				resource := action.GetResource().Resource
				if action.GetVerb() == "get" || action.GetVerb() == "list" || resource == "configmaps" && action.GetVerb() == "update" || tc.name == "pod-replaced-after-rpc" && resource == "pods" {
					continue
				}
				t.Fatalf("catalog activation mutated %s via %s", resource, action.GetVerb())
			}
			other, err := store.GetContainer(ctx, untargeted)
			if err != nil || other.CatalogProfileID != "" || readCatalogCM(t, ctx, cs, untargeted) != otherCatalog {
				t.Fatalf("activation changed the adjacent worker: %v", err)
			}
		})
	}
}

type activationResponse struct {
	Status, OperationID, FailedReason string
	Result                            *codex.CatalogActivation
}

func activateViaHTTP(t *testing.T, handler http.Handler, token, id string) activationResponse {
	t.Helper()
	path := "/v1/containers/" + id + "/catalog-profile"
	call := func(method, path, body string, code int) activationResponse {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out activationResponse
		if rec.Code != code || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s returned %d: %s", method, rec.Code, rec.Body.String())
		}
		return out
	}
	accepted := call("POST", path, `{"profileId":"prof-fixture"}`, http.StatusAccepted)
	if accepted.Status != "accepted" || accepted.OperationID == "" {
		t.Fatalf("invalid acceptance response: %+v", accepted)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		out := call("GET", path+"?operationId="+accepted.OperationID, "", http.StatusOK)
		if out.Status != "activating" {
			return out
		}
		select {
		case <-deadline.C:
			t.Fatal("catalog operation never completed")
		case <-tick.C:
		}
	}
}

func readCatalogCM(t *testing.T, ctx context.Context, cs *fake.Clientset, id string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(fixtureNS).Get(ctx, id+"-config", metav1.GetOptions{})
	if err != nil {
		t.Errorf("read catalog CM for %s: %v", id, err)
		return ""
	}
	return cm.Data[k8s.CMKeyModelCatalogJSON]
}

func seedResident(t *testing.T, ctx context.Context, store *sqlite.Store, creator *controlplane.Creator, operator *k8s.Client, cs *fake.Clientset, id, owner string) {
	t.Helper()
	base := environment.ResidentImage{Repository: "ghcr.io/example/resident", Tag: "baseline-v2.0"}
	asset := environment.ResidentImage{Repository: "ghcr.io/example/codex", Tag: "baseline-v2.0"}
	combination := environment.ResidentCombination{Base: base, Agents: map[string]environment.ResidentImage{"codex": asset}}
	snapshot, err := json.Marshal(codex.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	refs := k8s.DefaultRefs(fixtureNS, id)
	saved, err := json.Marshal(environment.K8sRefs{Deployment: refs.Deployment, Service: refs.Service, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims, Combination: &combination})
	if err != nil {
		t.Fatal(err)
	}
	const resources = `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`
	c := environment.Container{ID: id, Name: id, Framework: "codex", Status: "running", ConfigJSON: "{}", ResourcesJSON: resources, DesiredRevision: 1, OwnerUserID: owner, K8sRefsJSON: string(saved), CatalogSnapshotJSON: string(snapshot)}
	if err := store.RegisterEnvironment(ctx, &c); err != nil {
		t.Fatal(err)
	}
	projection, _, _, err := creator.PrepareProjection(ctx, c, combination.Agents)
	if err != nil {
		t.Fatal(err)
	}
	_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Framework: "codex", Namespace: fixtureNS,
		Image: environment.ImageSpec{Repository: base.Repository, Tag: base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: asset.Repository, Tag: asset.Tag}}, Config: projection,
		Resources:  environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}},
		SecretRefs: []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: id + "-paseo-password", Key: "password"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments(fixtureNS).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.UID = types.UID(id + "-deployment")
	if _, err := cs.AppsV1().Deployments(fixtureNS).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller := true
	set := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: id + "-rs", UID: types.UID(id + "-rs"), Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: dep.UID, Controller: &controller}}}}
	if _, err := cs.AppsV1().ReplicaSets(fixtureNS).Create(ctx, set, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id + "-pod", UID: types.UID(id + "-uid"), Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: set.UID, Controller: &controller}}}, Spec: dep.Spec.Template.Spec,
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "codex", ImageID: "sha256:base", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "codex-assets", ImageID: "sha256:asset", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
		}}
	if _, err := cs.CoreV1().Pods(fixtureNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func serveCentralFixture(t *testing.T, w http.ResponseWriter, req *http.Request, scenario, password string, finished chan<- []string, replacePod func()) {
	t.Helper()
	var requests []string
	defer func() { finished <- requests }()
	ws, err := websocket.Accept(w, req, nil)
	if err != nil {
		t.Errorf("WS accept: %v", err)
		return
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()
	var hello struct {
		Type, ClientID  string
		ProtocolVersion int
		Auth            struct{ Kind, Password string }
	}
	if wsjson.Read(ctx, ws, &hello) != nil || hello.Type != "hello" || hello.ClientID == "" || hello.ProtocolVersion != 1 || hello.Auth.Kind != "password" || hello.Auth.Password != password {
		t.Error("Paseo hello lacked the original password or valid protocol fields")
		return
	}
	write := func(kind string, payload map[string]any) bool {
		err := wsjson.Write(ctx, ws, map[string]any{"type": "session", "message": map[string]any{"type": kind, "payload": payload}})
		if err != nil {
			t.Errorf("Central write %s: %v", kind, err)
		}
		return err == nil
	}
	id := serverB
	if scenario == "server-id-mismatch" {
		id = serverA
	}
	if !write("status", map[string]any{"status": "server_info", "serverId": id, "protocolVersion": 1, "features": map[string]bool{"nonAgentMessageQueue": true, "hostMultiplexing": scenario == "standalone-route-with-original-id"}}) {
		return
	}
	agent := func(id, cwd, status string) map[string]any {
		return map[string]any{"id": id, "provider": "codex", "cwd": cwd, "status": status, "workspaceId": "B-workspace", "pendingPermissions": []any{}, "persistence": map[string]any{"provider": "codex", "sessionId": "thread-" + id}}
	}
	cwd := "/workspace"
	if scenario == "only-B" {
		cwd = "/workspace/project"
	}
	primary := agent("B-idle", cwd, "idle")
	if scenario == "directory-visible-no-live-runtime" {
		primary["persistence"] = nil
	}
	for {
		var inbound struct {
			Type    string
			Message json.RawMessage
		}
		if wsjson.Read(ctx, ws, &inbound) != nil {
			return
		}
		var msg request
		if err := json.Unmarshal(inbound.Message, &msg); err != nil {
			t.Errorf("invalid SDK request: %v", err)
			return
		}
		requests = append(requests, msg.Type)
		if inbound.Type != "session" || msg.RequestID == "" {
			t.Error("invalid correlated SDK request envelope")
			return
		}
		payload := map[string]any{"requestId": msg.RequestID}
		var response string
		switch msg.Type {
		case "fetch_agents_request":
			if msg.Page == nil || msg.Page.Limit != 200 || msg.IncludeBackground == nil || *msg.IncludeBackground || msg.Filter == nil || msg.Filter.IncludeArchived || msg.Filter.IncludeBackground {
				t.Error("agent enumeration widened scope or skipped pagination")
				return
			}
			entries := []map[string]any{}
			var next any
			if scenario != "zero-sessions" {
				entries = append(entries, map[string]any{"agent": primary})
			}
			if scenario == "only-B" && msg.Page.Cursor == "" {
				next = "B-page-2"
				child := agent("B-child", "/workspace/excluded", "idle")
				child["labels"] = map[string]string{"paseo.parent-agent-id": "B-idle"}
				internal := agent("B-internal", "/workspace/excluded", "idle")
				internal["internal"] = true
				entries = append(entries, map[string]any{"agent": child}, map[string]any{"agent": internal})
			} else if scenario == "only-B" && msg.Page.Cursor != "B-page-2" {
				t.Errorf("unexpected next cursor %q", msg.Page.Cursor)
			}
			payload["entries"], payload["pageInfo"] = entries, map[string]any{"hasMore": next != nil, "nextCursor": next}
			response = "fetch_agents_response"
		case "fetch_agent_request":
			if msg.AgentID != "B-idle" {
				t.Errorf("unexpected fetch target %q", msg.AgentID)
			}
			payload["agent"], payload["error"] = primary, nil
			response = "fetch_agent_response"
		case "refresh_providers_snapshot_request":
			if !reflect.DeepEqual(msg.Providers, []string{"codex"}) || msg.CWD != "/workspace" && msg.CWD != cwd {
				t.Errorf("unexpected directory refresh: %+v", msg)
			}
			payload["acknowledged"], response = true, "refresh_providers_snapshot_response"
		case "list_provider_models_request":
			if msg.Provider != "codex" || msg.CWD != "/workspace" && msg.CWD != cwd {
				t.Errorf("unexpected provider model lookup: %+v", msg)
			}
			model := profileModel
			if scenario == "native-model-missing" {
				model = "old-model"
			}
			payload["provider"], payload["models"], response = "codex", []map[string]any{{"id": model}}, "list_provider_models_response"
		case "refresh_agent_request":
			if msg.AgentID != "B-idle" {
				t.Errorf("unexpected refreshed agent %q", msg.AgentID)
			}
			var fields map[string]json.RawMessage
			if json.Unmarshal(inbound.Message, &fields) != nil || len(fields) != 3 {
				t.Error("refresh request must carry only type, correlation ID and selected agent ID")
			}
			if scenario == "lost-ack" {
				return
			}
			if scenario == "pod-replaced-after-rpc" {
				replacePod()
			}
			if scenario == "busy-on-native-recheck" {
				payload["code"], payload["requestType"], payload["error"] = "agent_refresh_failed", msg.Type, "Agent is busy or has pending work: B-idle"
				response = "rpc_error"
			} else {
				payload["status"], payload["agentId"], payload["timelineSize"], response = "agent_refreshed", msg.AgentID, 0, "status"
			}
		default:
			t.Errorf("unexpected RPC %q", msg.Type)
			return
		}
		if !write(response, payload) {
			return
		}
	}
}
