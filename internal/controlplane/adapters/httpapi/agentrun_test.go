package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

func assignHTTPTestProfile(t *testing.T, store *sqlite.Store, owner, worker, profile string) {
	t.Helper()
	if err := store.SetProfileAssignment(t.Context(), owner, worker, profile, true); err != nil {
		t.Fatal(err)
	}
}

func TestAgentRunRoutesUseAccountOwner(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	store := fixtureStore(s)
	// No dispatcher runs in this test. The production route only accepts work.
	s.agentRuns = agentrun.New(store, unavailableRunTarget{}, slog.New(slog.DiscardHandler))
	alice := createSessionFixtureUser(t, s, ctx, "alice")
	bob := createSessionFixtureUser(t, s, ctx, "bob")
	aliceCookie, bobCookie := authenticatedFixtureCookie(t, s, alice), authenticatedFixtureCookie(t, s, bob)
	const worker = "ctr-000000000001"
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "test worker", Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: alice.ID}); err != nil {
		t.Fatal(err)
	}
	const def = "/v1/agent-definitions/handoff/versions"
	definition := agentrun.Definition{Model: "offline/summary", SystemInstructions: "Summarize the record", Tools: []string{}}
	for _, cookie := range []*http.Cookie{aliceCookie, bobCookie} {
		rec := accountRequestTest(s, http.MethodPost, def, cookie, definition)
		if rec.Code != http.StatusCreated {
			t.Fatalf("definition publish = %d %s", rec.Code, rec.Body)
		}
	}
	assignHTTPTestProfile(t, store, alice.ID, worker, "handoff")
	for _, value := range []any{nil, []string{}, []string{"bash"}} {
		input := map[string]any{"model": definition.Model, "systemInstructions": definition.SystemInstructions, "tools": definition.Tools, "nativeTools": value}
		if rec := accountRequestTest(s, http.MethodPost, def, aliceCookie, input); rec.Code != http.StatusBadRequest {
			t.Fatalf("legacy nativeTools=%#v: %d %s", value, rec.Code, rec.Body)
		}
	}
	ref := wire.MCPToolRef{SourceID: "mcp-aaaaaaaaaaaaaaaaaaaaaaaa", ToolName: "lookup", Policy: "ask"}
	definition.MCPTools = []wire.MCPToolRef{ref, ref}
	if rec := accountRequestTest(s, http.MethodPost, def, aliceCookie, definition); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate MCP reference published = %d %s", rec.Code, rec.Body)
	}
	definition.MCPTools = definition.MCPTools[:1]
	definition.Tools = []string{wire.ReportTool}
	definition.ToolPolicies = map[string]string{wire.ReportTool: "ask"}
	definition.Skills = map[string]string{"summary": "Summarize this record."}
	published := accountRequestTest(s, http.MethodPost, def, aliceCookie, definition)
	var version agentrun.Version
	if published.Code != http.StatusCreated || json.Unmarshal(published.Body.Bytes(), &version) != nil ||
		version.Revision != 2 || !reflect.DeepEqual(version.Definition, definition) || version.ContentID != definition.ContentID() {
		t.Fatalf("published MCP revision = %d %s", published.Code, published.Body)
	}
	const collection = "/v1/agent-runs"
	submission := agentrun.Submission{DefinitionID: "handoff", WorkerID: worker, RequestKey: "event", Input: "work record"}
	if rec := accountRequestTest(s, http.MethodPost, collection, bobCookie, submission); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign Worker submission = %d %s", rec.Code, rec.Body)
	}
	rec := accountRequestTest(s, http.MethodPost, collection, aliceCookie, submission)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submission = %d %s", rec.Code, rec.Body)
	}
	var receipt agentrun.Receipt
	if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	path := collection + "/" + receipt.RunID
	if rec.Header().Get("Location") != path {
		t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), path)
	}
	for _, fixture := range []struct {
		cookie *http.Cookie
		want   int
	}{
		{nil, http.StatusUnauthorized}, {bobCookie, http.StatusNotFound}, {aliceCookie, http.StatusOK},
	} {
		rec := serveSession(s, http.MethodGet, path, fixture.cookie, "")
		if rec.Code != fixture.want {
			t.Fatalf("GET Run = %d %s, want %d", rec.Code, rec.Body, fixture.want)
		}
		if fixture.want == http.StatusOK {
			var run agentrun.Run
			if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil || run.Receipt != receipt || run.Status != agentrun.Accepted || run.Revision != 0 {
				t.Fatalf("GET Run = %+v, %v", run, err)
			}
		}
	}

	rec = accountRequestTest(s, http.MethodGet, collection, aliceCookie, nil)
	var history agentrun.RunPage
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(rec.Body.Bytes(), &history) != nil || len(history.Items) != 1 ||
		history.Items[0].Receipt != receipt || history.Items[0].AcceptedAt.IsZero() || history.Items[0].DispatchAt != nil {
		t.Fatalf("owner Run history = %d %s", rec.Code, rec.Body)
	}
	rec = accountRequestTest(s, http.MethodGet, collection, bobCookie, nil)
	history = agentrun.RunPage{}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &history) != nil || history.Items == nil || len(history.Items) != 0 {
		t.Fatalf("other account's Run history = %d %s", rec.Code, rec.Body)
	}
	for _, query := range []string{"?cursor=not-a-run-id", "?limit=101", "?limit=invalid"} {
		if rec := accountRequestTest(s, http.MethodGet, collection+query, aliceCookie, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid Run history query %s = %d %s", query, rec.Code, rec.Body)
		}
	}

	s.agentRuns = agentrun.New(store, nil, slog.New(slog.DiscardHandler))
	rec = accountRequestTest(s, http.MethodPost, collection, aliceCookie, submission)
	var replay agentrun.Receipt
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &replay) != nil || replay != receipt {
		t.Fatalf("replay without dispatcher = %d %s, want original receipt %+v", rec.Code, rec.Body, receipt)
	}
	submission.Input += " changed"
	if rec := accountRequestTest(s, http.MethodPost, collection, aliceCookie, submission); rec.Code != http.StatusConflict {
		t.Fatalf("conflicting replay without dispatcher = %d %s", rec.Code, rec.Body)
	}
	submission.RequestKey = "new-event"
	if rec := accountRequestTest(s, http.MethodPost, collection, aliceCookie, submission); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new request without dispatcher = %d %s", rec.Code, rec.Body)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != receipt.RunID {
		t.Fatalf("pending Runs after replay = %+v, %v", jobs, err)
	}
}

type unavailableRunTarget struct{}

func (unavailableRunTarget) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return nil, agentrun.ErrUnavailable
}
