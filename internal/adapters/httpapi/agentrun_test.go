package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestAgentRunRoutesUseAccountOwner(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	store := fixtureStore(s)
	// No dispatcher runs in this test. The production route only accepts work.
	s.SetAgentRuns(agentrun.New(store, unavailableRunTarget{}, slog.New(slog.DiscardHandler)))
	alice := createSessionFixtureUser(t, s, ctx, "alice")
	bob := createSessionFixtureUser(t, s, ctx, "bob")
	aliceCookie, bobCookie := authenticatedFixtureCookie(t, s, alice), authenticatedFixtureCookie(t, s, bob)
	const worker = "ctr-000000000001"
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "test worker", Framework: "omp", Status: "running", OwnerUserID: alice.ID}); err != nil {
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
}

type unavailableRunTarget struct{}

func (unavailableRunTarget) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return nil, agentrun.ErrUnavailable
}
