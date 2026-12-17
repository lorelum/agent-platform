package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/runworker"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

func TestAgentWebhookReceiptsSurviveRuleEditsAndRejectForgedOrChangedDeliveries(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := t.Context()
	store := fixtureStore(s)
	owner := createSessionFixtureUser(t, s, ctx, "results")
	other := createSessionFixtureUser(t, s, ctx, "other-results")
	cookie := authenticatedFixtureCookie(t, s, owner)
	const worker = "ctr-000000000009"
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "results", Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	target := &webhookPolicyWorker{}
	service := agentrun.New(store, target, slog.New(slog.DiscardHandler))
	secret := make(webhookFixtureKey, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	service.ConfigureWebhookSecrets(secret)
	s.agentRuns = service
	profile := agentrun.ProfileContent{Name: "Summary", Model: "offline/summary", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}}}
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", profile); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, worker, "summary")
	rule := agentrun.EventRule{TriggerTarget: agentrun.TriggerTarget{WorkerID: worker, DefinitionID: "summary", Enabled: true, RequiresResult: true},
		Source: "test-source", EventType: "completed", InputTemplate: "Result {{payload.subject}}"}
	const rules = "/v1/agent-event-rules"
	created := accountRequestTest(s, http.MethodPost, rules, cookie, rule)
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &rule) != nil {
		t.Fatalf("create event rule: %d %s", created.Code, created.Body)
	}
	deliver := func(id, body string, auth bool, want int) agentrun.Trigger {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/agent-webhooks/"+rule.ID, strings.NewReader(body))
		ts := fmt.Sprint(time.Now().Unix())
		req.Header.Set("X-AP-Timestamp", ts)
		req.Header.Set("X-AP-Event-ID", id)
		if auth {
			mac := hmac.New(sha256.New, secret)
			fmt.Fprintf(mac, "v1\n%s\n%s\n%s\n%s", rule.ID, ts, id, body)
			req.Header.Set("X-AP-Signature", hex.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("event %s: %d %s, want %d", id, w.Code, w.Body, want)
		}
		var trigger agentrun.Trigger
		if want == http.StatusAccepted && json.Unmarshal(w.Body.Bytes(), &trigger) != nil {
			t.Fatalf("invalid trigger response %s", w.Body)
		}
		return trigger
	}
	const body = `{"type":"completed","payload":{"subject":"{{not_a_second_lookup}}"}}`
	deliver("forged", body, false, http.StatusUnauthorized)
	first := deliver("first", body, true, http.StatusAccepted)
	second := deliver("second", body, true, http.StatusAccepted)
	if first.RunID == second.RunID || first.ConversationID == second.ConversationID || first.Status != "accepted" || !first.RequiresResult {
		t.Fatalf("independent observations: %+v %+v", first, second)
	}
	if len(target.probes) != 0 {
		t.Fatalf("default policies unexpectedly probed Worker: %+v", target.probes)
	}
	profile.ToolPolicies = map[string]string{wire.ResultTool: "ask"}
	if _, err := store.PublishProfile(ctx, owner.ID, "summary", 1, profile); err != nil {
		t.Fatal(err)
	}
	if deniedPolicy := deliver("policy-unavailable", body, true, http.StatusAccepted); deniedPolicy.Status != "not_dispatched" || deniedPolicy.Reason != "result_policy_unavailable" || deniedPolicy.RunID != "" || len(target.probes) != 0 {
		t.Fatalf("requiresResult without unattended save_result allow did not reject before probing: %+v, probes=%+v", deniedPolicy, target.probes)
	}
	rule.RequiresResult = false
	if updated := accountRequestTest(s, http.MethodPut, rules+"/"+rule.ID, cookie, rule); updated.Code != http.StatusOK {
		t.Fatalf("update webhook requiresResult: %d %s", updated.Code, updated.Body)
	}
	deliver("forged-override", body, false, http.StatusUnauthorized)
	denied := deliver("override", body, true, http.StatusAccepted)
	if denied.Status != "not_dispatched" || denied.Reason != agentrun.FailurePolicyOverridesUnavailable ||
		denied.RunID != "" || denied.ConversationID != "" || len(target.probes) != 1 ||
		target.probes[0].Owner != owner.ID || target.probes[0].WorkerID != worker {
		t.Fatalf("old Worker did not produce a scoped rejection: %+v, probes=%+v", denied, target.probes)
	}
	target.supported = true
	if replay := deliver("override", body, true, http.StatusAccepted); replay.ID != denied.ID || replay.Reason != denied.Reason || replay.RunID != "" || len(target.probes) != 1 {
		t.Fatalf("replay re-evaluated policy support: %+v, probes=%+v", replay, target.probes)
	}
	if current := deliver("supported", body, true, http.StatusAccepted); current.Status != "accepted" || current.RunID == "" || len(target.probes) != 2 {
		t.Fatalf("supported override rejected: %+v, probes=%+v", current, target.probes)
	}
	renamed := rule
	renamed.Source = "different-source"
	if res := accountRequestTest(s, http.MethodPut, rules+"/"+rule.ID, cookie, renamed); res.Code != http.StatusConflict {
		t.Errorf("change webhook source: %d %s", res.Code, res.Body)
	}
	if replay := deliver("first", body, true, http.StatusAccepted); replay.RunID != first.RunID || replay.ConversationID != first.ConversationID {
		t.Fatalf("source edit changed event identity: %+v", replay)
	}
	rule.InputTemplate = "{{payload.subject}}"
	if updated := accountRequestTest(s, http.MethodPut, rules+"/"+rule.ID, cookie, rule); updated.Code != http.StatusOK {
		t.Fatalf("update webhook template: %d %s", updated.Code, updated.Body)
	}
	deliver("invalid-first-turn", `{"type":"completed","payload":{"subject":"/compact"}}`, true, http.StatusUnprocessableEntity)
	if err := store.SetProfileAssignment(ctx, owner.ID, worker, "summary", false); err != nil {
		t.Fatal(err)
	}
	if removed := deliver("removed", body, true, http.StatusAccepted); removed.RunID != "" || removed.Reason != "profile_not_assigned" {
		t.Fatalf("detached profile received work: %+v", removed)
	}
	rule.InputTemplate = "New template {{payload.absent}}"
	rule.Enabled = false
	if updated := accountRequestTest(s, http.MethodPut, rules+"/"+rule.ID, cookie, rule); updated.Code != http.StatusOK {
		t.Fatalf("pause event rule: %d %s", updated.Code, updated.Body)
	}
	if replay := deliver("first", body, true, http.StatusAccepted); replay.RunID != first.RunID || replay.ID != first.ID {
		t.Fatalf("lost original receipt on replay: %+v", replay)
	}
	deliver("first", body+" ", true, http.StatusConflict)
	if paused := deliver("paused", body, true, http.StatusAccepted); paused.RunID != "" || paused.Reason != "rule_disabled" {
		t.Fatalf("paused receipt: %+v", paused)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 3 || jobs[0].Input != "Result {{not_a_second_lookup}}" || len(target.probes) != 2 {
		t.Fatalf("intake produced unexpected Runs: %+v, %v", jobs, err)
	}
	path := "/v1/agent-triggers?ruleId=" + rule.ID
	for _, who := range []struct {
		cookie *http.Cookie
		code   int
	}{{cookie, http.StatusOK}, {authenticatedFixtureCookie(t, s, other), http.StatusNotFound}} {
		res := serveSession(s, http.MethodGet, path, who.cookie, "")
		if res.Code != who.code {
			t.Fatalf("trigger history: got %d %s, want %d", res.Code, res.Body, who.code)
		}
	}
}

type webhookPolicyWorker struct {
	unavailableRunTarget
	supported bool
	probes    []agentrun.Scope
}

func (w *webhookPolicyWorker) ConversationCapabilities(_ context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	w.probes = append(w.probes, scope)
	return agentrun.RunCapabilities{PolicyOverrides: w.supported}, nil
}

type webhookFixtureKey []byte

func (key webhookFixtureKey) WebhookSecret(context.Context, string, string) ([]byte, error) {
	return key, nil
}

func TestAgentArtifactDownloadIsRunScopedAndKeepsTextWhenWorkerIsOffline(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := t.Context()
	store := fixtureStore(s)
	owner := createSessionFixtureUser(t, s, ctx, "result-download")
	outside := createSessionFixtureUser(t, s, ctx, "result-stranger")
	cookie, other := authenticatedFixtureCookie(t, s, owner), authenticatedFixtureCookie(t, s, outside)
	const worker = "ctr-000000000009"
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "results", Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	fixture := &resultReadFixture{contents: []byte("# 结果文件\n")}
	svc := agentrun.New(store, fixture, slog.New(slog.DiscardHandler))
	s.agentRuns = svc
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/summary", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}},
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, worker, "summary")
	receipt, err := svc.Submit(ctx, owner.ID, agentrun.Submission{DefinitionID: "summary", WorkerID: worker, Input: "work", RequestKey: "download"})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending Runs: %+v, %v", jobs, err)
	}
	j := jobs[0]
	j.VolumeUID = "bound-pvc"
	version, bound, err := store.BindAgentRun(ctx, j, "original-pod")
	if err != nil || !bound || version.ToolPolicies[wire.ResultTool] != "allow" {
		t.Fatalf("bind tool revision: %+v, %v, %v", version, bound, err)
	}
	j.Status, j.Revision, j.ContentID = agentrun.Dispatching, version.Revision, version.ContentID
	hash := sha256.Sum256(fixture.contents)
	fixture.runID, fixture.cid = receipt.RunID, receipt.ConversationID
	fixture.artifact = wire.Artifact{ID: strings.Repeat("a", 64), Name: "结果.md", Size: int64(len(fixture.contents)), SHA256: hex.EncodeToString(hash[:])}
	// Lose the observation between publication and indexing; a replacement Pod
	// on the same volume can recover metadata without revising this outcome.
	if err := store.RecordAgentRun(ctx, j, agentrun.Unknown, "original text", "worker_pod_replaced"); err != nil {
		t.Fatal(err)
	}
	runPath := "/v1/agent-runs/" + receipt.RunID
	before := serveSession(s, http.MethodGet, runPath, cookie, "")
	if !strings.Contains(before.Body.String(), `"artifacts":[]`) {
		t.Fatalf("expected lost index: %s", before.Body)
	}
	recovered := serveSession(s, http.MethodGet, runPath+"?refreshArtifacts=true", cookie, "")
	if recovered.Code != http.StatusOK || !strings.Contains(recovered.Body.String(), `"status":"unknown"`) || !strings.Contains(recovered.Body.String(), fixture.artifact.SHA256) {
		t.Fatalf("recover result index: %d %s", recovered.Code, recovered.Body)
	}
	path := runPath + "/artifacts/" + fixture.artifact.ID
	if res := serveSession(s, http.MethodGet, path, other, ""); res.Code != http.StatusNotFound || fixture.reads != 0 {
		t.Fatalf("foreign artifact request reached Worker: %d, reads=%d", res.Code, fixture.reads)
	}
	res := serveSession(s, http.MethodGet, path, cookie, "")
	kind, params, err := mime.ParseMediaType(res.Header().Get("Content-Disposition"))
	if res.Code != http.StatusOK || res.Body.String() != string(fixture.contents) || err != nil || kind != "attachment" || params["filename"] != fixture.artifact.Name {
		t.Fatalf("original GET: %d %q, %v %v", res.Code, res.Body, params, err)
	}
	fixture.offline = true
	if res := serveSession(s, http.MethodGet, path, cookie, ""); res.Code != http.StatusServiceUnavailable {
		t.Fatalf("offline original: %d %s", res.Code, res.Body)
	}
	if res := serveSession(s, http.MethodGet, runPath, cookie, ""); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "original text") {
		t.Fatalf("offline Run: %d %s", res.Code, res.Body)
	}
	fixture.offline, fixture.replaced = false, true
	if res := serveSession(s, http.MethodGet, path, cookie, ""); res.Code != http.StatusGone || fixture.reads != 1 {
		t.Fatalf("replacement PVC reached file read: %d, reads=%d", res.Code, fixture.reads)
	}
	if err := store.DeleteContainer(ctx, worker); err != nil {
		t.Fatal(err)
	}
	// The production adapter detects a purged Worker from SQLite before
	// consulting the cluster or attempting a file read.
	s.agentRuns = agentrun.New(store, runworker.New(store, nil), slog.New(slog.DiscardHandler))
	if res := serveSession(s, http.MethodGet, path, cookie, ""); res.Code != http.StatusGone {
		t.Fatalf("purged Worker download: %d %s", res.Code, res.Body)
	}
	if res := serveSession(s, http.MethodGet, path, other, ""); res.Code != http.StatusNotFound {
		t.Fatalf("foreign purged Worker download: %d %s", res.Code, res.Body)
	}
	if res := serveSession(s, http.MethodGet, runPath, cookie, ""); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "original text") {
		t.Fatalf("purged Worker Run: %d %s", res.Code, res.Body)
	}
}

type resultReadFixture struct {
	unavailableRunTarget
	artifact          wire.Artifact
	contents          []byte
	runID, cid        string
	reads             int
	offline, replaced bool
}

func (f *resultReadFixture) Target(_ context.Context, job agentrun.Job) (agentrun.Target, error) {
	if f.offline || job.PodUID != "" || job.RunID != f.runID {
		return nil, agentrun.ErrUnavailable
	}
	return f, nil
}
func (*resultReadFixture) PodUID() string { return "replacement-pod" }
func (f *resultReadFixture) ResultVolumeUID() string {
	if f.replaced {
		return "empty-pvc"
	}
	return "bound-pvc"
}
func (f *resultReadFixture) Artifacts(_ context.Context, id string, q wire.ArtifactQuery) ([]wire.Artifact, error) {
	if id != f.runID || q.ConversationID != f.cid || q.VolumeUID != "bound-pvc" {
		return nil, agentrun.ErrArtifactUnavailable
	}
	return []wire.Artifact{f.artifact}, nil
}
func (f *resultReadFixture) Artifact(ctx context.Context, id, aid string, q wire.ArtifactQuery) ([]byte, error) {
	if _, err := f.Artifacts(ctx, id, q); err != nil || aid != f.artifact.ID {
		return nil, agentrun.ErrArtifactUnavailable
	}
	f.reads++
	return f.contents, nil
}
func (*resultReadFixture) Start(context.Context, wire.Manifest) (wire.Observation, error) {
	return wire.Observation{}, agentrun.ErrUnavailable
}
func (*resultReadFixture) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, agentrun.ErrUnavailable
}
