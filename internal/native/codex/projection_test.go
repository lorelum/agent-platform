package codex_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/native/codex"
)

type projectionCallerFunc func(context.Context, string, string, any) (json.RawMessage, error)

func (f projectionCallerFunc) Call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error) {
	return f(ctx, containerID, method, params)
}

func TestVerifyProjectionIPC(t *testing.T) {
	const container = "codex-worker"
	sha := strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var callErr error
	r := codex.NewCatalogReloader(projectionCallerFunc(func(gotCtx context.Context, gotContainer, method string, params any) (json.RawMessage, error) {
		if gotCtx != ctx || gotContainer != container || method != "agent/verify-codex-catalog-projection" || !reflect.DeepEqual(params, map[string]any{"catalogSHA256": sha}) {
			t.Fatalf("unexpected IPC call: container %q, method %q, params %#v", gotContainer, method, params)
		}
		if callErr != nil {
			return nil, callErr
		}
		return json.RawMessage(`{"catalogSHA256":"` + sha + `","file":{"status":"succeeded"},"modelIds":["alpha","zeta","😀","\ue000"]}`), nil
	}))
	got, err := r.VerifyProjection(ctx, container, sha)
	want := &codex.CatalogProjection{CatalogSHA256: sha, File: codex.ActivationOutcome{Status: "succeeded"}, ModelIDs: []string{"alpha", "zeta", "😀", "\ue000"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("projection = %+v, %v; want %+v", got, err, want)
	}

	for _, callErr = range []error{
		workerops.ErrConnectionLost,
		&apperr.RPCError{Code: -32601, Message: "method not found"},
	} {
		if got, err := r.VerifyProjection(ctx, container, sha); got != nil || !errors.Is(err, callErr) {
			t.Fatalf("IPC failure %v: got %+v, %v", callErr, got, err)
		}
	}
}

func TestDecodeCatalogProjection(t *testing.T) {
	sha := strings.Repeat("a", 64)
	const success = `{"status":"succeeded"}`
	const timeout = `{"status":"unknown","reason":"projection-timeout"}`
	const invalid = `{"status":"failed","reason":"invalid-catalog"}`
	frame := func(file, fields string) string {
		return `{"catalogSHA256":"` + sha + `","file":` + file + fields + `}`
	}
	verify := func(raw string) (*codex.CatalogProjection, error) {
		r := codex.NewCatalogReloader(projectionCallerFunc(func(context.Context, string, string, any) (json.RawMessage, error) {
			return json.RawMessage(raw), nil
		}))
		return r.VerifyProjection(context.Background(), "codex-worker", sha)
	}
	for _, tc := range []struct {
		file string
		want codex.ActivationOutcome
	}{
		{timeout, codex.ActivationOutcome{Status: "unknown", Reason: "projection-timeout"}},
		{invalid, codex.ActivationOutcome{Status: "failed", Reason: "invalid-catalog"}},
	} {
		want := tc.want
		got, err := verify(frame(tc.file, `,"modelIds":[]`))
		if err != nil || got == nil || got.CatalogSHA256 != sha || got.File != want || got.ModelIDs == nil || len(got.ModelIDs) != 0 {
			t.Fatalf("%s: got %+v, %v", want.Status, got, err)
		}
	}

	for _, tc := range []struct{ name, raw string }{
		{"malformed", `{`},
		{"wrong digest", strings.Replace(frame(success, `,"modelIds":["a"]`), sha, strings.Repeat("b", 64), 1)},
		{"activation report", frame(success, `,"discovery":{"status":"succeeded"},"directories":[],"sessions":[],"modelIds":["a"]`)},
		{"unsupported status", frame(`{"status":"skipped"}`, `,"modelIds":[]`)},
		{"wrong reason", frame(`{"status":"unknown","reason":"projection-changed"}`, `,"modelIds":[]`)},
		{"success reason", frame(`{"status":"succeeded","reason":null}`, `,"modelIds":["a"]`)},
		{"missing modelIds", frame(timeout, ``)},
		{"null modelIds", frame(invalid, `,"modelIds":null`)},
		{"non-success with models", frame(timeout, `,"modelIds":["a"]`)},
		{"success without models", frame(success, `,"modelIds":[]`)},
		{"non-string slug", frame(success, `,"modelIds":[null]`)},
		{"duplicate slug", frame(success, `,"modelIds":["a","a"]`)},
		{"unsorted slugs", frame(success, `,"modelIds":["z","a"]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := verify(tc.raw); got != nil || err == nil {
				t.Fatalf("accepted incompatible response %s: %+v, %v", tc.raw, got, err)
			}
		})
	}
}
