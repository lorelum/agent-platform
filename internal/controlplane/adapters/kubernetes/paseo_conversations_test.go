package k8s

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/runworker"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestPaseoAgentConversationTwoIdleTabsClientGoRequests(t *testing.T) {
	ctx := context.Background()
	const ns, id, uid = "agents", "ctr-000000000001", "pod-current"
	dns := id + "." + ns + ".svc.cluster.local"
	refs := environment.K8sRefs{Deployment: id, Service: id, Complete: true, Combination: &environment.ResidentCombination{
		Base:       environment.ResidentImage{Repository: "fixture/worker", Tag: "base"},
		Agents:     map[string]environment.ResidentImage{"omp": {Repository: "fixture/omp", Tag: "omp"}},
		MCPVersion: "1",
	}}
	const claimName, claimUID = "fixture-omp-state", "original-pvc"
	refs.VolumeClaims = map[string]string{"omp-state": claimName}
	labels := bridgeWorkerLabels(environment.ObjectRefs{ContainerID: id, Deployment: id})
	ownerRef := func(kind string, uid types.UID) []metav1.OwnerReference {
		controller := true
		return []metav1.OwnerReference{{Kind: kind, UID: uid, Controller: &controller}}
	}
	spec := corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "codex", Image: refs.Combination.Base.Reference()}},
		InitContainers: []corev1.Container{{Name: "omp-assets", Image: refs.Combination.Agents["omp"].Reference()}},
	}
	pods := &corev1.PodList{Items: []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: uid, Labels: labels, OwnerReferences: ownerRef("ReplicaSet", "rs-uid")}, Spec: spec,
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "codex", ImageID: "worker", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "omp-assets", ImageID: "omp", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
		},
	}}}
	root := makeBridgeCertificate(t, "worker-root", nil)
	roots := x509.NewCertPool()
	roots.AddCert(root.cert)
	trust := &bridgeTrust{issuer: root.cert, signer: root.key, workerRoots: roots}
	certData := bridgeMust(trust.issue(uid, dns, time.Now()))
	pair := bridgeMust(tls.X509KeyPair(certData[bridgeCertKey], certData[bridgePrivateKey]))
	var bridgeProbes atomic.Int64
	var dispatching atomic.Bool
	var runCommandsV2 atomic.Bool
	var customVersion atomic.Bool
	var customMCP atomic.Bool
	var thinkingLevel atomic.Bool
	var pauseVolumeRead atomic.Bool
	var pvcReads, starts atomic.Int64
	firstVolumeRead := make(chan struct{})
	allowVolumeRead := make(chan struct{})
	started := make(chan wire.Manifest, 2)
	const fixtureMCPSource = "mcp-111111111111111111111111"
	const fixtureSkillName = "sample-skill"
	bridge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dispatching.Load() {
			switch r.Method {
			case http.MethodHead:
				w.Header().Set(wire.ResultCapability, "1")
				if customVersion.Load() {
					w.Header().Set(wire.CustomRuntimeCapability, customruntime.Version)
					w.Header().Set(wire.SkillDirsCapability, "1")
					w.Header().Set(wire.PolicyOverridesCapability, "1")
				}
				if customMCP.Load() {
					w.Header().Set(wire.CustomMCPCapability, "1")
				}
				if thinkingLevel.Load() {
					w.Header().Set(wire.ThinkingLevelCapability, "1")
				}
				if runCommandsV2.Load() {
					w.Header().Set(wire.RunCommandsV2Capability, "1")
				}
			case http.MethodGet:
				if strings.HasSuffix(r.URL.Path, "/mcp-tools") {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode([]wire.MCPToolRef{{SourceID: fixtureMCPSource, ToolName: "search", Policy: "ask"}})
					return
				}
			case http.MethodPost:
				var manifest wire.Manifest
				if err := json.NewDecoder(r.Body).Decode(&manifest); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				starts.Add(1)
				started <- manifest
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(wire.Observation{RunID: manifest.RunID, PodUID: uid,
					Revision: manifest.Revision, ContentID: manifest.ContentID, RuntimeVersion: manifest.RuntimeVersion, Status: wire.Succeeded, Result: "recovered"})
				return
			}
		}
		bridgeProbes.Add(1)
		w.Header().Set("X-AP-Agent-Conversations", "1")
		w.WriteHeader(http.StatusNoContent)
	}))
	bridge.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
	bridge.StartTLS()
	defer bridge.Close()
	var requests atomic.Int64
	var replaced, withdrawn atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var object any
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/pods"):
			object = pods
			if replaced.Load() {
				copy := pods.DeepCopy()
				copy.Items[0].UID = "replacement"
				object = copy
			}
		case strings.HasSuffix(path, "/replicasets"):
			object = &appsv1.ReplicaSetList{Items: []appsv1.ReplicaSet{{ObjectMeta: metav1.ObjectMeta{Name: "rs", UID: "rs-uid", Labels: labels, OwnerReferences: ownerRef("Deployment", "dep-uid")}}}}
		case strings.Contains(path, "/deployments/"):
			object = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: id, UID: "dep-uid", Labels: labels}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: spec}}}
		case strings.Contains(path, "/services/"):
			object = &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: id, Labels: labels}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: map[string]string{LabelWorker: id}, Ports: []corev1.ServicePort{{Name: "bridge", Port: bridgePort, TargetPort: intstr.FromInt(bridgePort)}}}}
		case strings.HasSuffix(path, "/persistentvolumeclaims/"+claimName):
			if pauseVolumeRead.Load() {
				if pvcReads.Add(1) == 1 {
					w.WriteHeader(http.StatusGatewayTimeout)
					_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonTimeout, Code: http.StatusGatewayTimeout})
					close(firstVolumeRead)
					return
				}
				select {
				case <-allowVolumeRead:
				case <-r.Context().Done():
					return
				}
			}
			object = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: claimName, UID: claimUID, Labels: labels}}
		case strings.HasSuffix(path, "/"+bridgeSecretName(id)):
			object = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bridgeSecretName(id), Labels: labels, Annotations: map[string]string{bridgePodUIDKey: uid}}, Data: certData}
		case strings.HasSuffix(path, "/"+passwordSecretName(id)):
			immutable := true
			object = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: passwordSecretName(id), UID: "fixture-credential", Labels: labels}, Immutable: &immutable, Data: map[string][]byte{"password": []byte(base64.RawURLEncoding.EncodeToString(make([]byte, 32)))}}
		case strings.HasSuffix(path, "/"+bridgeTargetConfigMap):
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Labels: targetConfigLabels()}}
			if !withdrawn.Load() {
				cm.Data = map[string]string{id + ".json": bridgeTargetJSON(targetForPod(uid, dns))}
			}
			object = cm
		default:
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(object)
	}))
	defer api.Close()
	clientset := bridgeMust(kubernetes.NewForConfig(&rest.Config{Host: api.URL, QPS: -1}))
	operator := &Client{namespace: ns, clientset: clientset, bridge: trust, bridgeDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, bridge.Listener.Addr().String())
	}}
	dbPath := filepath.Join(t.TempDir(), "conversations.db")
	store := bridgeMust(storage.Open(ctx, dbPath))
	defer store.Close()
	seedV2Profile := func(defID string, rev int64, name string, skills map[string]string, mcpTools []wire.MCPToolRef) agentrun.Profile {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if skills == nil {
			skills = map[string]string{}
		}
		if mcpTools == nil {
			mcpTools = []wire.MCPToolRef{}
		}
		def := agentrun.Definition{
			Model: "offline/demo", SystemInstructions: "summarize",
			Tools: []string{}, NativeTools: []string{}, ToolPolicies: map[string]string{},
			Skills: skills, MCPTools: mcpTools, RuntimeVersion: customruntime.Version,
		}
		skillsJSON, _ := json.Marshal(def.Skills)
		mcpJSON, _ := json.Marshal(def.MCPTools)
		if _, err := db.ExecContext(ctx, `INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,official_version,thinking_level,native_tools,tools,tool_policies,skills,mcp_tools)
			VALUES(?,?,?,?,?,?,?,?,'','','[]','[]','{}',?,?)`,
			"history-owner", defID, rev, name, def.Model, def.SystemInstructions, def.ContentID(), def.RuntimeVersion, string(skillsJSON), string(mcpJSON)); err != nil {
			t.Fatal(err)
		}
		return agentrun.Profile{ProfileSummary: agentrun.ProfileSummary{ID: defID, Revision: rev, ContentID: def.ContentID()}}
	}
	owner := accounts.User{ID: "history-owner", Username: "history-owner", Enabled: true, Revision: 1}
	if err := store.CreateAccount(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "omp", Status: "running", CustomEnabled: true, OwnerUserID: owner.ID, K8sRefsJSON: string(bridgeMust(json.Marshal(refs)))}); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	env := environment.NewService(store, operator, operator, nil, ns, logger)
	admission := bridgeMust(usecase.NewPaseoAdmission(ctx, env, store, operator, "example.test", ns))
	runs := agentrun.New(store, runworker.New(store, operator), logger)
	admission.SetAgentConversations(runs)
	bridgeMust(store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{Name: "Summary", Model: "offline/demo", SystemInstructions: "summarize"}))
	assign := func(profile string) {
		t.Helper()
		if err := store.SetProfileAssignment(ctx, owner.ID, id, profile, true); err != nil {
			t.Fatal(err)
		}
	}
	assign("summary")
	workerScope := agentrun.Scope{Owner: owner.ID, WorkerID: id, PodUID: uid,
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}
	const polls = 10
	var tabs [2]agentrun.Snapshot
	for i := range tabs {
		receipt := bridgeMust(runs.Submit(ctx, owner.ID, agentrun.Submission{WorkerID: id, DefinitionID: "summary", RequestKey: string(rune('a' + i)), Input: "work"}))
		jobs := bridgeMust(store.PendingAgentRuns(ctx))
		if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "fixture_before_start"); err != nil {
			t.Fatal(err)
		}
		tabs[i] = bridgeMust(runs.Snapshot(ctx, workerScope, receipt.ConversationID))
	}
	for range polls * len(tabs) {
		if _, _, err := admission.AgentConversations(ctx, id, uid, false); err != nil {
			t.Fatal(err)
		}
	}
	baseline, baselineBridge := requests.Swap(0), bridgeProbes.Swap(0)
	check := func(want string) {
		t.Helper()
		_, _, err := admission.AgentConversations(ctx, id, uid, true)
		if want == "" && err == nil {
			return
		}
		var refusal *usecase.PaseoAdmissionError
		if want == "" || !errors.As(err, &refusal) || refusal.Code != want {
			t.Fatalf("history authorization = %v, want %q", err, want)
		}
	}
	for _, tab := range tabs {
		check("")
		bridgeMust(runs.Snapshot(ctx, workerScope, tab.ConversationID))
	}
	snapshots := requests.Swap(0)
	for range polls {
		for _, tab := range tabs {
			check("")
			p, err := runs.Events(ctx, workerScope, tab.ConversationID, tab.Cursor, nil)
			if err != nil || len(p.Events) != 0 || p.Cursor != tab.Cursor {
				t.Fatalf("idle page %+v, %v", p, err)
			}
		}
	}
	optimized, optimizedBridge := requests.Load(), bridgeProbes.Load()
	t.Logf("two idle tabs, %d polls each: Kubernetes %d -> %d, Worker HEAD %d -> %d, two initial snapshots %d Kubernetes requests", polls, baseline, optimized, baselineBridge, optimizedBridge, snapshots)
	if optimized >= baseline || optimizedBridge != 0 || baselineBridge != int64(polls*len(tabs)) {
		t.Fatal("idle reads still probe the Worker or did not reduce Kubernetes requests")
	}
	bridgeMust(store.CreateProfile(ctx, owner.ID, "result-writer", "", agentrun.ProfileContent{
		Name: "Result", Model: "offline/demo", SystemInstructions: "write a result",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}},
	}))
	assign("result-writer")
	t.Run("result dispatch recovers from PVC lookup timeout", func(t *testing.T) {
		pauseVolumeRead.Store(true)
		defer pauseVolumeRead.Store(false)
		customVersion.Store(true)
		defer customVersion.Store(false)
		dispatching.Store(true)
		defer dispatching.Store(false)
		submission := agentrun.Submission{WorkerID: id, DefinitionID: "result-writer", RequestKey: "volume-retry", Input: "work"}
		receipt := bridgeMust(runs.Submit(ctx, owner.ID, submission))
		dispatchCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); runs.Serve(dispatchCtx) }()
		defer func() { stop(); <-done }()
		select {
		case <-firstVolumeRead:
		case <-dispatchCtx.Done():
			t.Fatal("dispatcher did not attempt the PVC lookup")
		}
		close(allowVolumeRead)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			r := bridgeMust(runs.Get(ctx, owner.ID, receipt.RunID))
			if r.Status == agentrun.Failed {
				t.Fatalf("PVC timeout became terminal: %+v", r)
			}
			if r.Status == agentrun.Succeeded {
				if starts.Load() != 1 || pvcReads.Load() < 2 || r.Result != "recovered" {
					t.Fatalf("recovered Run %+v after %d PVC reads and %d starts", r, pvcReads.Load(), starts.Load())
				}
				m := <-started
				if m.RunID != receipt.RunID || m.ConversationID != receipt.ConversationID || m.VolumeUID != claimUID || m.Mode != wire.Unattended ||
					m.Revision != r.Revision || m.ToolPolicies[wire.ResultTool] != "allow" {
					t.Fatalf("recovered wrong manifest: %+v", m)
				}
				if replay := bridgeMust(runs.Submit(ctx, owner.ID, submission)); replay != receipt {
					t.Fatalf("request-key replay changed the Run: %+v", replay)
				}
				break
			}
			select {
			case <-dispatchCtx.Done():
				t.Fatalf("Run did not recover from timeout: %+v", r)
			case <-tick.C:
			}
		}
	})
	t.Run("old bridge or OMP assets do not poison conversation history", func(t *testing.T) {
		dispatching.Store(true)
		defer dispatching.Store(false)
		customVersion.Store(true)
		defer customVersion.Store(false)
		customMCP.Store(true)
		defer customMCP.Store(false)
		dispatchCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); runs.Serve(dispatchCtx) }()
		defer func() { stop(); <-done }()
		plain := agentrun.ProfileContent{Name: "Summary", Model: "offline/demo", SystemInstructions: "summarize"}
		wantSkillMarker := customruntime.SkillDirMarker(fixtureSkillName)
		seedV2Profile("with-skills", 1, "Summary", map[string]string{fixtureSkillName: wantSkillMarker}, nil)
		assign("with-skills")
		const sourceID = fixtureMCPSource
		mcpRefs := []wire.MCPToolRef{
			{SourceID: sourceID, ToolName: "search", Policy: "ask"},
		}
		seedV2Profile("with-mcp", 1, "Summary", nil, mcpRefs)
		assign("with-mcp")
		mcpRun := func(key string) agentrun.Receipt {
			return bridgeMust(runs.Submit(ctx, owner.ID, agentrun.Submission{
				WorkerID: id, DefinitionID: "with-mcp", RequestKey: key, Input: "/mcp:" + sourceID + ":search",
			}))
		}
		catalog := func() []agentrun.DefinitionSummary {
			t.Helper()
			_, scope, err := admission.AgentConversations(dispatchCtx, id, uid, false)
			if err != nil {
				t.Fatal(err)
			}
			return bridgeMust(runs.Definitions(dispatchCtx, scope))
		}
		if defs := catalog(); len(defs) != 2 || defs[0].DefinitionID != "result-writer" || defs[1].DefinitionID != "summary" ||
			len(defs[0].Commands) != 0 || len(defs[1].Commands) != 0 {
			t.Fatalf("old runner catalog = %+v", defs)
		}
		await := func(receipt agentrun.Receipt, status, failure string) agentrun.Run {
			t.Helper()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				r := bridgeMust(runs.Get(dispatchCtx, owner.ID, receipt.RunID))
				if !agentrun.Active(r.Status) {
					if r.Status != status || r.Failure != failure || r.Revision == 0 {
						t.Fatalf("Run outcome = %+v, want %s/%s with a bound revision", r, status, failure)
					}
					return r
				}
				select {
				case <-dispatchCtx.Done():
					t.Fatalf("Run stayed active: %+v", r)
				case <-tick.C:
				}
			}
		}
		first := bridgeMust(runs.StartConversation(dispatchCtx, workerScope, "", agentrun.ConversationInput{
			DefinitionID: "summary", WorkspaceID: "workspace", MessageID: "first", Input: "hello",
		}))
		await(first, agentrun.Succeeded, "")
		if m := <-started; m.RunID != first.RunID || len(m.Skills) != 0 || m.Input != "hello" {
			t.Fatalf("old runner plain manifest = %+v", m)
		}
		before := starts.Load()
		follow := func(messageID, input string) agentrun.Receipt {
			return bridgeMust(runs.StartConversation(dispatchCtx, workerScope, first.ConversationID, agentrun.ConversationInput{
				MessageID: messageID, Input: input,
			}))
		}
		await(follow("compact", "/compact"), agentrun.Failed, agentrun.FailureRunCommandsUnavailable)
		forced := bridgeMust(runs.Submit(dispatchCtx, owner.ID, agentrun.Submission{
			WorkerID: id, DefinitionID: "result-writer", RequestKey: "old-forced-result", Input: "/tool:save_result\u00a0write a result",
		}))
		await(forced, agentrun.Failed, agentrun.FailureRunCommandsUnavailable)
		version := seedV2Profile("summary", 2, "Summary", map[string]string{fixtureSkillName: wantSkillMarker}, nil)
		if _, err := runs.StartConversation(dispatchCtx, workerScope, first.ConversationID, agentrun.ConversationInput{
			MessageID: "old-assets-admit", Input: "continue",
		}); !errors.Is(err, apperr.ErrConflict) {
			t.Fatalf("non-V2 admission of skills revision = %v, want conflict", err)
		}
		runCommandsV2.Store(true)
		_, commandScope, err := admission.AgentConversations(dispatchCtx, id, uid, false)
		if err != nil {
			t.Fatal(err)
		}
		// The authorized write probe saw V2, but the bound target probe must
		// independently refuse the downgrade before Start.
		runCommandsV2.Store(false)
		rejected := bridgeMust(runs.StartConversation(dispatchCtx, commandScope, first.ConversationID, agentrun.ConversationInput{
			MessageID: "old-assets", Input: "continue",
		}))
		if r := await(rejected, agentrun.Failed, agentrun.FailureRunCommandsUnavailable); r.Revision != version.Revision || starts.Load() != before {
			t.Fatalf("old runner received a command or skills manifest: %+v, starts %d -> %d", r, before, starts.Load())
		}
		stale := bridgeMust(runs.StartCommandConversation(dispatchCtx, commandScope, "", agentrun.ConversationInput{
			DefinitionID: "with-mcp", WorkspaceID: "workspace", MessageID: "stale-mcp", Input: "/mcp:" + sourceID + ":search",
		}))
		await(stale, agentrun.Failed, agentrun.FailureRunCommandsUnavailable)
		if starts.Load() != before {
			t.Fatal("stale command was delivered to a non-V2 Worker")
		}
		await(mcpRun("v1-mcp"), agentrun.Failed, agentrun.FailureRunCommandsUnavailable)
		runCommandsV2.Store(true)
		defs := catalog()
		if len(defs) != 4 || defs[1].DefinitionID != "summary" || len(defs[1].Commands) != 2 ||
			defs[2].DefinitionID != "with-mcp" || len(defs[2].Commands) != 2 || defs[2].Commands[1].Name != "mcp:"+sourceID+":search" ||
			defs[1].Commands[0].Name != "compact" || defs[1].Commands[1].Name != "skill:"+fixtureSkillName {
			t.Fatalf("upgraded runner catalog = %+v", defs)
		}
		if defs[0].DefinitionID != "result-writer" || len(defs[0].Commands) != 2 || defs[0].Commands[1].Name != "tool:save_result" {
			t.Fatalf("result command missing from upgraded runner catalog: %+v", defs[0])
		}
		compact, skill, resultCmd, remote := defs[1].Commands[0], defs[1].Commands[1], defs[0].Commands[1], defs[2].Commands[1]
		if compact.Description == "" || !strings.Contains(skill.Description, fixtureSkillName) ||
			strings.Contains(skill.Description, wantSkillMarker) ||
			skill.ArgumentHint != "[input]" || resultCmd.Description == "" || resultCmd.ArgumentHint != "<instructions>" ||
			!strings.Contains(remote.Description, "search") || strings.Contains(remote.Description, sourceID) || remote.ArgumentHint != "[JSON object]" {
			t.Fatalf("invalid command metadata: compact=%+v skill=%+v result=%+v MCP=%+v", compact, skill, resultCmd, remote)
		}
		workerScope.RunCapabilities.CommandsV2 = true
		workerScope.RunCapabilities.SkillDirs = true
		next := follow("new-assets", "/skill:"+fixtureSkillName+" next")
		await(next, agentrun.Succeeded, "")
		if m := <-started; m.RunID != next.RunID || m.PreviousRunID != first.RunID || m.Skills[fixtureSkillName] != wantSkillMarker {
			t.Fatalf("new runner received incorrect history or revision: %+v", m)
		}
		mcpReceipt := mcpRun("v2-mcp")
		await(mcpReceipt, agentrun.Succeeded, "")
		if m := <-started; m.RunID != mcpReceipt.RunID || m.Mode != wire.Unattended || m.VolumeUID != "" ||
			len(m.MCPTools) != len(mcpRefs) || m.MCPTools[0] != mcpRefs[0] {
			t.Fatalf("MCP dispatch lost the bound reference or used result storage: %+v", m)
		}
		profile, err := store.CreateProfile(ctx, owner.ID, "managed", "", agentrun.ProfileContent{
			Name: "Managed", Model: plain.Model, SystemInstructions: "Use the approved runtime.",
		})
		if err != nil {
			t.Fatal(err)
		}
		assign(profile.ID)
		submit := func(key string) agentrun.Receipt {
			return bridgeMust(runs.Submit(ctx, owner.ID, agentrun.Submission{
				WorkerID: id, DefinitionID: profile.ID, RequestKey: key, Input: "Write a report.",
			}))
		}
		before = starts.Load()
		customVersion.Store(false)
		incompatible := await(submit("missing-bundle"), agentrun.Failed, agentrun.FailureCustomRuntimeUnavailable)
		if incompatible.RequiredRuntimeVersion != customruntime.Version || incompatible.ObservedRuntimeVersion != "" || starts.Load() != before {
			t.Fatalf("unavailable runtime received Start or false evidence: %+v", incompatible)
		}
		customVersion.Store(true)
		managed := await(submit("installed-bundle"), agentrun.Succeeded, "")
		m := <-started
		if managed.RequiredRuntimeVersion != customruntime.Version || managed.ObservedRuntimeVersion != customruntime.Version ||
			m.RuntimeVersion != managed.RequiredRuntimeVersion || m.VolumeUID != "" || m.Mode != wire.Unattended ||
			len(m.NativeTools) != 0 || len(m.Tools) != 0 || len(m.Skills) != 0 || len(m.MCPTools) != 0 {
			t.Fatalf("empty profile received resources or lost its runtime binding: %+v %+v", managed, m)
		}
		_, err = store.PublishProfile(ctx, owner.ID, profile.ID, profile.Revision, agentrun.ProfileContent{
			Name: "Managed", Model: plain.Model, ThinkingLevel: "high", SystemInstructions: "Use the approved runtime.",
		})
		if err != nil {
			t.Fatal(err)
		}
		before = starts.Load()
		missing := await(submit("missing-thinking"), agentrun.Failed, agentrun.FailureThinkingLevelUnavailable)
		if starts.Load() != before || missing.ContentID == managed.ContentID {
			t.Fatal("explicit thinking was silently ignored or missing from the bound content identity")
		}
		thinkingLevel.Store(true)
		nextManaged := await(submit("with-thinking"), agentrun.Succeeded, "")
		if m := <-started; m.ThinkingLevel != "high" || m.Revision != nextManaged.Revision || m.ContentID != missing.ContentID {
			t.Fatalf("did not deliver the revision-bound thinking level: %+v", m)
		}
	})
	withdrawn.Store(true)
	check(usecase.PaseoTargetChanged)
	withdrawn.Store(false)
	replaced.Store(true)
	check(usecase.PaseoTargetChanged)
	replaced.Store(false)
	owner.Enabled, owner.Revision = false, 2
	if err := store.UpdateAccount(ctx, owner, 1); err != nil {
		t.Fatal(err)
	}
	check(usecase.PaseoRevoked)
}
