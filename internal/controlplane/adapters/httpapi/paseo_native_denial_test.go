package httpapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestPaseoUnselectedNativeToolMTLS(t *testing.T) {
	ctx := t.Context()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	owner := createSessionFixtureUser(t, server, ctx, "native-denial-owner")
	other := createSessionFixtureUser(t, server, ctx, "native-denial-other")
	const worker, pod, otherWorker, otherPod = "ctr-000000000001", "pod-a", "ctr-000000000002", "pod-b"
	const profile, workspace = "read-only", "workspace"
	const refs = `{"complete":true,"service":"worker","combination":{"agents":{"omp":{"repository":"fixture"}}}}`
	for id, ownerID := range map[string]string{worker: owner.ID, otherWorker: other.ID} {
		if err := store.RegisterEnvironment(ctx, &environment.Container{
			ID: id, Name: id, Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: ownerID, K8sRefsJSON: refs,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const fixtureSkill = "sample-skill"
	const fixtureMCPSource = "mcp-111111111111111111111111"
	const fixtureMCPTool = "lookup"
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, profile, 1, "Read only", "offline/smoke", "Summarize", "", agentrun.ProfileCapabilities{
		NativeTools: []string{"read"},
		MCPTools:    []wire.MCPToolRef{{SourceID: fixtureMCPSource, ToolName: fixtureMCPTool, Policy: "allow"}},
	})
	assignHTTPTestProfile(t, store, owner.ID, worker, profile)
	target := &nativeDenialTarget{pod: pod, mcpSource: fixtureMCPSource, mcpTool: fixtureMCPTool}
	pods := &nativeDenialPods{
		fixtureConversationPods: fixtureConversationPods{
			uids: map[string]string{worker: pod, otherWorker: otherPod}, commandsV2: true, runtimeVersion: customruntime.Version, customMCP: true, skillDirs: true, policyOverrides: true,
		},
		target: target,
	}
	admission, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, pods, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	runs := agentrun.New(store, pods, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)
	listener, client, files := nativeDenialListener(t, NewPaseoAdmissionHandler(admission))
	call := func(id, pod, suffix string, body any, status int, result any) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		method := http.MethodPost
		if body == nil {
			method = http.MethodGet
		}
		req, err := http.NewRequestWithContext(ctx, method, listener.URL+"/internal/paseo/v1/workers/"+id+"/agent-conversations"+suffix, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-AP-Pod-UID", pod)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		payload, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("%s %s = %d %s (%v), want %d", id, suffix, res.StatusCode, payload, err, status)
		}
		if code, ok := result.(string); ok {
			want, _ := json.Marshal(map[string]string{"code": code})
			if !bytes.Equal(bytes.TrimSpace(payload), want) {
				t.Fatalf("%s %s = %s, want %s", id, suffix, payload, want)
			}
		} else if err := json.Unmarshal(payload, result); err != nil {
			t.Fatal(err)
		}
	}
	seed := func(key string) agentrun.Receipt {
		t.Helper()
		var receipt agentrun.Receipt
		call(worker, pod, "", agentrun.ConversationInput{DefinitionID: profile, WorkspaceID: workspace, MessageID: key, Input: "seed"}, http.StatusAccepted, &receipt)
		return receipt
	}
	bind := func(definition string, receipt agentrun.Receipt, status string) {
		t.Helper()
		job := agentrun.Job{Run: agentrun.Run{Receipt: receipt, DefinitionID: definition, Status: agentrun.Accepted}, Owner: owner.ID}
		bound, ok, err := store.BindAgentRun(ctx, job, pod)
		if err != nil || !ok {
			t.Fatalf("bind fixture Run: %t, %v", ok, err)
		}
		job.Status, job.Revision = agentrun.Dispatching, bound.Revision
		if err := store.RecordAgentRun(ctx, job, status, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	eligible := seed("existing")
	bind(profile, eligible, agentrun.Succeeded)
	active := seed("active")
	bind(profile, active, agentrun.Running)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runs.Serve(runCtx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	first := agentrun.ConversationInput{DefinitionID: profile, WorkspaceID: workspace, MessageID: "denied-first", Input: `/tool:bash {"command":"printf safe"}`}
	follow := map[string]string{"messageId": "denied-follow", "input": first.Input}
	call(worker, pod, "/command-turns", first, http.StatusConflict, "run_command_not_selected")
	call(worker, pod, "/"+eligible.ConversationID+"/command-turns", follow, http.StatusConflict, "run_command_not_selected")
	call(worker, pod, "/"+active.ConversationID+"/command-turns", follow, http.StatusConflict, "conflict")
	call(otherWorker, otherPod, "/command-turns", first, http.StatusNotFound, "not_found")
	call(otherWorker, otherPod, "/"+eligible.ConversationID+"/command-turns", follow, http.StatusNotFound, "not_found")
	call(worker, pod, "", first, http.StatusBadRequest, "invalid_request")
	call(worker, pod, "/"+eligible.ConversationID+"/runs", follow, http.StatusBadRequest, "invalid_request")
	call(worker, pod, "/"+active.ConversationID+"/runs/"+active.RunID+"/steer", follow, http.StatusConflict, "conflict")
	// A selected name on a different source and an unselected name on the
	// selected source must both be refused before persisting a turn.
	for _, input := range []string{
		"/mcp:mcp-ffffffffffffffffffffffff:" + fixtureMCPTool + " {}",
		"/mcp:" + fixtureMCPSource + ":unselected {}",
	} {
		first.Input = input
		follow["input"] = input
		call(worker, pod, "/command-turns", first, http.StatusConflict, wire.RunCommandNotSelected)
		call(worker, pod, "/"+eligible.ConversationID+"/command-turns", follow, http.StatusConflict, wire.RunCommandNotSelected)
		call(worker, pod, "/"+active.ConversationID+"/command-turns", follow, http.StatusConflict, "conflict")
		call(otherWorker, otherPod, "/command-turns", first, http.StatusNotFound, "not_found")
		call(otherWorker, otherPod, "/"+eligible.ConversationID+"/command-turns", follow, http.StatusNotFound, "not_found")
	}
	pods.customMCP = false
	call(worker, pod, "/command-turns", first, http.StatusConflict, wire.RunCommandNotSelected)
	call(worker, pod, "/"+eligible.ConversationID+"/command-turns", follow, http.StatusConflict, wire.RunCommandNotSelected)

	if probe := os.Getenv("AP_CENTRAL_DENIAL_PROBE"); probe != "" {
		config, err := json.Marshal(map[string]string{
			"origin": listener.URL, "caFile": files[0], "certFile": files[1], "keyFile": files[2],
			"workerId": worker, "podUid": pod, "otherWorkerId": otherWorker, "otherPodUid": otherPod,
			"profileId": profile, "workspaceId": workspace, "conversationId": eligible.ConversationID,
			"activeConversationId": active.ConversationID, "runId": active.RunID,
		})
		if err != nil {
			t.Fatal(err)
		}
		configFile := filepath.Join(t.TempDir(), "fixture.json")
		if err := os.WriteFile(configFile, config, 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(ctx, "node", probe, configFile).CombinedOutput(); err != nil {
			t.Fatalf("Central denial probe: %v\n%s", err, out)
		} else {
			t.Logf("%s", out)
		}
	}

	pending, err := store.PendingAgentRuns(ctx)
	if err != nil || len(pending) != 1 || pending[0].RunID != active.RunID {
		t.Fatalf("denial inserted a dispatchable Run: %+v, %v", pending, err)
	}
	scope := agentrun.Scope{Owner: owner.ID, WorkerID: worker}
	convs, err := store.RunConversations(ctx, scope)
	if err != nil || len(convs) != 2 || !slices.ContainsFunc(convs, func(c agentrun.Conversation) bool { return c.ConversationID == eligible.ConversationID }) {
		t.Fatalf("denial changed conversation set: %+v, %v", convs, err)
	}
	for _, receipt := range []agentrun.Receipt{eligible, active} {
		snapshot, err := store.ConversationSnapshot(ctx, scope, receipt.ConversationID)
		if err != nil || len(snapshot.Runs) != 1 || snapshot.Runs[0].RunID != receipt.RunID {
			t.Fatalf("denial changed Run history: %+v, %v", snapshot.Runs, err)
		}
	}
	if starts, controls := target.starts.Load(), target.controls.Load(); starts != 0 || controls != 0 {
		t.Fatalf("denial reached Worker: Start=%d Control=%d", starts, controls)
	}

	// A selected tool on an unavailable source is admitted, then the bound
	// Worker reports the source failure before it begins the turn.
	first.Input = "/mcp:" + fixtureMCPSource + ":" + fixtureMCPTool + " {}"
	first.MessageID = "selected-source-unavailable"
	var unavailable agentrun.Receipt
	call(worker, pod, "/command-turns", first, http.StatusAccepted, &unavailable)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		run, err := runs.Get(ctx, owner.ID, unavailable.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !agentrun.Active(run.Status) {
			if run.Status != agentrun.Failed || run.Failure != wire.MCPSourceUnavailable || target.starts.Load() != 1 || target.controls.Load() != 0 {
				t.Fatalf("selected unavailable MCP source did not fail at Worker: %+v, Start=%d Control=%d", run, target.starts.Load(), target.controls.Load())
			}
			break
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("selected unavailable MCP source never reached terminal state: %+v", run)
		}
	}

	// Test admission without letting the dispatcher change the persisted Run
	// state while the ordinary-route replay and conflict cases are exercised.
	stop()
	<-done
	const writer = "writer"
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, writer, 1, "Writer", "offline/smoke", "Write results.", "", agentrun.ProfileCapabilities{
		Tools:        []string{wire.ResultTool},
		ToolPolicies: map[string]string{wire.ResultTool: "allow"},
		Skills:       map[string]string{fixtureSkill: ""},
	})
	assignHTTPTestProfile(t, store, owner.ID, worker, writer)
	initial := func(definition, key, input string) agentrun.ConversationInput {
		return agentrun.ConversationInput{DefinitionID: definition, WorkspaceID: workspace, MessageID: key, Input: input}
	}
	next := func(key, input string) map[string]string {
		return map[string]string{"messageId": key, "input": input}
	}
	commands := []struct{ key, input string }{
		{"result", "/tool:save_result Summary result"},
		{"skill", "/skill:" + fixtureSkill + " Summary result"},
	}
	for _, command := range commands {
		input := command.input
		call(worker, pod, "", initial(profile, "ordinary-denied-first", input), http.StatusConflict, wire.RunCommandNotSelected)
		call(worker, pod, "/"+eligible.ConversationID+"/runs", next("ordinary-denied-follow", input), http.StatusConflict, wire.RunCommandNotSelected)
		call(worker, pod, "/"+active.ConversationID+"/runs", next("ordinary-active", input), http.StatusConflict, "conflict")
		call(otherWorker, otherPod, "", initial(profile, "ordinary-cross-first", input), http.StatusNotFound, "not_found")
		call(otherWorker, otherPod, "/"+eligible.ConversationID+"/runs", next("ordinary-cross-follow", input), http.StatusNotFound, "not_found")
	}
	convs, err = store.RunConversations(ctx, scope)
	if err != nil || len(convs) != 3 {
		t.Fatalf("ordinary command refusal changed the conversation set: %+v, %v", convs, err)
	}
	for _, receipt := range []agentrun.Receipt{eligible, active} {
		snapshot, err := store.ConversationSnapshot(ctx, scope, receipt.ConversationID)
		if err != nil || len(snapshot.Runs) != 1 || snapshot.Runs[0].RunID != receipt.RunID {
			t.Fatalf("ordinary command refusal changed Run history: %+v, %v", snapshot.Runs, err)
		}
	}
	accept := func(definition, key, input string) {
		t.Helper()
		firstBody := initial(definition, key+"-first", input)
		var first, follow, replay agentrun.Receipt
		call(worker, pod, "", firstBody, http.StatusAccepted, &first)
		followPath := "/" + first.ConversationID + "/runs"
		followBody := next(key+"-follow", input)
		call(worker, pod, followPath, followBody, http.StatusConflict, "conflict")
		// Finish the predecessor without dispatching it.
		bind(definition, first, agentrun.Succeeded)
		call(worker, pod, followPath, followBody, http.StatusAccepted, &follow)
		if first.RunID == follow.RunID || first.ConversationID != follow.ConversationID {
			t.Fatalf("ordinary continuation not bound to a new Run: first=%+v follow=%+v", first, follow)
		}
		runtimeVersion := pods.runtimeVersion
		if definition == writer {
			pods.runtimeVersion = "incompatible-runtime"
		}
		defer func() { pods.runtimeVersion = runtimeVersion }()
		call(worker, pod, "", firstBody, http.StatusAccepted, &replay)
		if replay != first {
			t.Fatalf("ordinary first replay changed receipt: %+v -> %+v", first, replay)
		}
		call(worker, pod, followPath, followBody, http.StatusAccepted, &replay)
		if replay != follow {
			t.Fatalf("ordinary continuation replay changed receipt: %+v -> %+v", follow, replay)
		}
	}
	for _, command := range commands {
		accept(writer, "selected-"+command.key, command.input)
	}

	pods.runtimeVersion, pods.commandsV2, pods.policyOverrides = customruntime.Version, true, false
	// Publish a default-policy revision of profile before exercising override admission.
	if _, err := store.PublishProfile(ctx, owner.ID, profile, 1, agentrun.ProfileContent{
		Name: "Read only", Model: "offline/smoke", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{NativeTools: []string{"read"}, MCPTools: []wire.MCPToolRef{}},
	}); err != nil {
		t.Fatal(err)
	}
	server.agentRuns = runs
	ownerCookie, otherCookie := authenticatedFixtureCookie(t, server, owner), authenticatedFixtureCookie(t, server, other)
	sub := agentrun.Submission{WorkerID: worker, DefinitionID: profile, RequestKey: "direct-default", Input: "Summarize"}
	direct := func(cookie *http.Cookie, status int, code string) (receipt agentrun.Receipt) {
		t.Helper()
		res := accountRequestTest(server, http.MethodPost, "/v1/agent-runs", cookie, sub)
		if res.Code != status || code != "" && !bytes.Contains(res.Body.Bytes(), []byte(`"code":"`+code+`"`)) {
			t.Fatalf("direct %s = %d %s; want %d %s", sub.RequestKey, res.Code, res.Body, status, code)
		}
		if status == http.StatusAccepted {
			if err := json.Unmarshal(res.Body.Bytes(), &receipt); err != nil {
				t.Fatal(err)
			}
		}
		return receipt
	}
	defaultReceipt := direct(ownerCookie, http.StatusAccepted, "")
	original, err := store.GetProfile(ctx, owner.ID, profile, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishProfile(ctx, owner.ID, profile, original.Revision, agentrun.ProfileContent{
		Name: "Result approval", Model: "offline/smoke", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{
			Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "ask"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	const denied = agentrun.FailurePolicyOverridesUnavailable
	if replay := direct(ownerCookie, http.StatusAccepted, ""); replay != defaultReceipt || pods.directProbes != 0 {
		t.Fatalf("default submission/replay should not probe: receipt=%+v probes=%d", replay, pods.directProbes)
	}
	pendingBeforeOverride, err := store.PendingAgentRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub.RequestKey = "direct-override"
	direct(otherCookie, http.StatusNotFound, "")
	if pods.directProbes != 0 {
		t.Fatal("foreign direct submission probed Worker")
	}
	direct(ownerCookie, http.StatusConflict, denied)
	var replay agentrun.Receipt
	call(worker, pod, "", initial(profile, "existing", "seed"), http.StatusAccepted, &replay)
	if replay != eligible {
		t.Fatalf("manual first replay changed after profile edit: %+v", replay)
	}
	call(worker, pod, "", initial(profile, "override-first", "Summarize"), http.StatusConflict, denied)
	call(worker, pod, "/"+eligible.ConversationID+"/runs", next("override-next", "Summarize"), http.StatusConflict, denied)
	call(worker, pod, "/"+active.ConversationID+"/runs", next("override-active", "Summarize"), http.StatusConflict, "conflict")
	call(otherWorker, otherPod, "/"+eligible.ConversationID+"/runs", next("override-next", "Summarize"), http.StatusNotFound, "not_found")
	if pendingAfter, err := store.PendingAgentRuns(ctx); err != nil || len(pendingAfter) != len(pendingBeforeOverride) {
		t.Fatalf("refused policy override created a Run: before=%d after=%d (%v)", len(pendingBeforeOverride), len(pendingAfter), err)
	}
	var definitions struct{ Definitions []agentrun.DefinitionSummary }
	call(worker, pod, "/definitions?includeCommands=false", nil, http.StatusOK, &definitions)
	has := func(id string) bool {
		return slices.ContainsFunc(definitions.Definitions, func(d agentrun.DefinitionSummary) bool { return d.DefinitionID == id })
	}
	if has(profile) || !has(writer) {
		t.Fatalf("older Worker directory should omit the override profile but keep defaults: %+v", definitions.Definitions)
	}
	pods.policyOverrides = true
	directReceipt := direct(ownerCookie, http.StatusAccepted, "")
	if pods.directProbes != 2 {
		t.Fatalf("direct override submissions did not probe exactly once each: %d", pods.directProbes)
	}
	call(worker, pod, "/definitions?includeCommands=false", nil, http.StatusOK, &definitions)
	if !has(profile) || !has(writer) {
		t.Fatalf("capable Worker directory should include default and override profiles: %+v", definitions.Definitions)
	}
	var manualFirst, manualFollow agentrun.Receipt
	call(worker, pod, "", initial(profile, "override-first", "Summarize"), http.StatusAccepted, &manualFirst)
	call(worker, pod, "/"+eligible.ConversationID+"/runs", next("override-next", "Summarize"), http.StatusAccepted, &manualFollow)
	pods.policyOverrides = false
	if replay := direct(ownerCookie, http.StatusAccepted, ""); replay != directReceipt || pods.directProbes != 2 {
		t.Fatalf("direct override replay re-probed or changed receipt: %+v, probes=%d", replay, pods.directProbes)
	}
	call(worker, pod, "", initial(profile, "override-first", "Summarize"), http.StatusAccepted, &replay)
	if replay != manualFirst {
		t.Fatalf("manual override replay changed receipt: %+v", replay)
	}
	call(worker, pod, "/"+eligible.ConversationID+"/runs", next("override-next", "Summarize"), http.StatusAccepted, &replay)
	if replay != manualFollow {
		t.Fatalf("manual continuation replay changed receipt: %+v", replay)
	}
}

type nativeDenialPods struct {
	fixtureConversationPods
	target       *nativeDenialTarget
	directProbes int
}

func (p *nativeDenialPods) ConversationCapabilities(ctx context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	if scope.PodUID == "" {
		p.directProbes++
		scope.PodUID = p.uids[scope.WorkerID]
	}
	return p.fixtureConversationPods.ConversationCapabilities(ctx, scope)
}

func (p *nativeDenialPods) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return p.target, nil
}

type nativeDenialTarget struct {
	pod               string
	mcpSource, mcpTool string
	starts, controls  atomic.Int32
}

func (p *nativeDenialTarget) PodUID() string { return p.pod }

func (p *nativeDenialTarget) CustomRuntimeVersion() string { return customruntime.Version }

func (p *nativeDenialTarget) SupportsRunCommandsV2() bool { return true }

func (p *nativeDenialTarget) SupportsPolicyOverrides() bool { return true }

func (p *nativeDenialTarget) Start(_ context.Context, manifest wire.Manifest) (wire.Observation, error) {
	p.starts.Add(1)
	command, err := wire.ParseRunCommand(manifest.Input)
	if err != nil || command.Kind != "mcp" || command.SourceID != p.mcpSource || command.Name != p.mcpTool {
		return wire.Observation{}, agentrun.ErrUnavailable
	}
	return wire.Observation{
		RunID: manifest.RunID, PodUID: p.pod, Revision: manifest.Revision, ContentID: manifest.ContentID,
		RuntimeVersion: manifest.RuntimeVersion, Status: wire.Failed, Failure: wire.MCPSourceUnavailable,
	}, nil
}

func (p *nativeDenialTarget) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, agentrun.ErrUnavailable
}

func (p *nativeDenialTarget) Control(context.Context, string, wire.Control) error {
	p.controls.Add(1)
	return agentrun.ErrUnavailable
}

// Use independently signed client and server leafs so requests traverse a real
// TLS listener with verified chains and the production SPIFFE identity check.
func nativeDenialListener(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client, [3]string) {
	t.Helper()
	listener := httptest.NewUnstartedServer(handler)
	t.Cleanup(listener.Close)
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := func(serial int64, name string, ca bool, usage x509.ExtKeyUsage, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, []byte, []byte, *ecdsa.PrivateKey) {
		t.Helper()
		private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			BasicConstraintsValid: true, IsCA: ca, KeyUsage: x509.KeyUsageDigitalSignature,
		}
		if ca {
			tpl.KeyUsage |= x509.KeyUsageCertSign
			parent, signer = tpl, private
		} else {
			tpl.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			if usage == x509.ExtKeyUsageClientAuth {
				tpl.URIs = []*url.URL{uri}
			} else {
				tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, parent, &private.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return parsed, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), private
	}
	ca, caPEM, _, signer := cert(1, "paseo-fixture-ca", true, 0, nil, nil)
	_, serverPEM, serverKey, _ := cert(2, "paseo-fixture-server", false, x509.ExtKeyUsageServerAuth, ca, signer)
	_, clientPEM, clientKey, _ := cert(3, "paseo-fixture-central", false, x509.ExtKeyUsageClientAuth, ca, signer)
	pair := func(certPEM, key []byte) tls.Certificate {
		t.Helper()
		pair, err := tls.X509KeyPair(certPEM, key)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	listener.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair(serverPEM, serverKey)}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	listener.StartTLS()
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair(clientPEM, clientKey)}}}
	t.Cleanup(transport.CloseIdleConnections)
	var paths [3]string
	dir := t.TempDir()
	for i, file := range []struct {
		name string
		data []byte
	}{{"ca.pem", caPEM}, {"central.pem", clientPEM}, {"central-key.pem", clientKey}} {
		paths[i] = filepath.Join(dir, file.name)
		if err := os.WriteFile(paths[i], file.data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return listener, &http.Client{Transport: transport, Timeout: 5 * time.Second}, paths
}
