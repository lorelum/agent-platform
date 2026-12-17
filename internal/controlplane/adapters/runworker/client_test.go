package runworker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
)

func TestStartRequiresExplicitUnclaimedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		proof  string
		want   error
	}{
		{"confirmed capacity", http.StatusTooManyRequests, "1", agentrun.ErrStartUnclaimed},
		{"legacy capacity", http.StatusTooManyRequests, "", agentrun.ErrStartRejected},
		{"invalid manifest", http.StatusUnprocessableEntity, "1", agentrun.ErrStartRejected},
		{"conflict", http.StatusConflict, "1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.proof != "" {
					w.Header().Set(wire.UnclaimedHeader, tc.proof)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			worker := target{url: srv.URL + wire.Path, conn: srv.Client().Transport}
			_, err := worker.Start(context.Background(), wire.Manifest{RunID: "fixture"})
			if tc.want != nil && !errors.Is(err, tc.want) || tc.want == nil &&
				(err == nil || errors.Is(err, agentrun.ErrStartRejected) || errors.Is(err, agentrun.ErrStartUnclaimed)) {
				t.Fatalf("start error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestObserveDecodesLegacyWorkerReportWireKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != wire.Path+"run-legacy" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runId":"run-legacy","podUid":"pod-1","revision":1,"contentId":"sha256:abc","runtimeVersion":"ap-custom/v2","status":"succeeded","report":"legacy worker final text"}`))
	}))
	defer srv.Close()
	worker := target{url: srv.URL + wire.Path, conn: srv.Client().Transport, uid: "pod-1"}
	obs, err := worker.Observe(context.Background(), "run-legacy")
	if err != nil {
		t.Fatalf("observe legacy worker: %v", err)
	}
	if obs.Status != wire.Succeeded || obs.Result != "legacy worker final text" {
		t.Fatalf("decoded observation = %+v, want succeeded with legacy text", obs)
	}
}
