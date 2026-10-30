package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// These route tests only exercise request acceptance; provisioning is reconciler work.
func TestWakeRouteStateMatrix(t *testing.T) {
	for _, tt := range []struct {
		state  string
		status int
		code   string
	}{
		{"released", 202, ""}, {"creating", 202, ""}, {"running", 200, ""},
		{"failed", 409, "INVALID_STATE"}, {"deleting", 409, "INVALID_STATE"}, {"missing", 404, "NOT_FOUND"},
	} {
		t.Run(tt.state, func(t *testing.T) {
			op := &httpFakeOperator{}
			reg := &httpFakeRegistrar{err: errors.New("native health is not probed")}
			s, store := newCreatorTestServer(t, op, reg)
			if tt.state != "missing" {
				if err := createHTTPFixtureContainer(store, context.Background(), &environment.Container{ID: "wake-id", Name: "user-name", Framework: "codex", Status: tt.state}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.state == "released" {
				setWakeTestRefs(t, store, "wake-id")
			}
			rec := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/wake-id/wake", "test-token")
			if rec.Code != tt.status {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tt.status)
			}
			if tt.code != "" {
				if got := decodeError(t, rec).Error.Code; got != tt.code {
					t.Fatalf("code=%s, want %s", got, tt.code)
				}
			} else {
				var body struct {
					ContainerID string `json:"containerId"`
					Status      string `json:"status"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				want := tt.state
				if want == "released" {
					want = "creating"
				}
				if body.ContainerID != "wake-id" || body.Status != want {
					t.Fatalf("response=%+v", body)
				}
				// Repeated acceptance stays idempotent without waiting for reconciliation.
				again := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/wake-id/wake", "test-token")
				if again.Code != tt.status {
					t.Fatalf("repeat=%d body=%s", again.Code, again.Body.String())
				}
			}
			if tt.state == "missing" {
				if _, err := store.GetContainer(context.Background(), "wake-id"); !errors.Is(err, apperr.ErrNotFound) {
					t.Fatalf("wake implicitly registered container: %v", err)
				}
			}
			if calls, _ := op.counts(); calls != 0 {
				t.Fatalf("HTTP request provisioned container %d times", calls)
			}
			if calls, _ := reg.counts(); calls != 0 {
				t.Fatalf("HTTP request registered runtime %d times", calls)
			}
		})
	}
}

func TestWakeDependenciesAndAuth(t *testing.T) {
	s := newTestServer(t, "test-token")
	s.lifecycle = nil
	rec := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/c1/wake", "")
	if rec.Code != 401 {
		t.Fatalf("unauthenticated=%d", rec.Code)
	}
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/c1/wake", "test-token")
	if rec.Code != 503 || decodeError(t, rec).Error.Code != "INTERNAL" {
		t.Fatalf("no lifecycle=%d %s", rec.Code, rec.Body.String())
	}
	for _, unavailable := range []string{"operator", "runtime"} {
		t.Run(unavailable, func(t *testing.T) {
			s, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
			var op environment.WorkerOperator = &httpFakeOperator{}
			var reg environment.RuntimeRegistrar = environment.NewUnavailableRuntimeRegistrar()
			if unavailable == "operator" {
				op = nil
				reg = &httpFakeRegistrar{}
			}
			setHTTPTestCreator(s, newHTTPTestCreator(store, op, httpFakeWaiter{}, reg, s.cfg, s.logger))
			if err := createHTTPFixtureContainer(store, context.Background(), &environment.Container{ID: "c1", Name: "c1", Framework: "codex", Status: "released"}); err != nil {
				t.Fatal(err)
			}
			setWakeTestRefs(t, store, "c1")
			rec := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/c1/wake", "test-token")
			if rec.Code != 503 || decodeError(t, rec).Error.Code != "INTERNAL" {
				t.Fatalf("dependency=%d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

type wakeBusyOperator struct {
	*httpFakeOperator
	entered chan struct{}
	resume  chan struct{}
}

func (o *wakeBusyOperator) DeleteWithPVCs(ctx context.Context, _ environment.ObjectRefs) error {
	close(o.entered)
	select {
	case <-o.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWakeBusyReturnsConflictWithoutWaiting(t *testing.T) {
	s, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	op := &wakeBusyOperator{httpFakeOperator: &httpFakeOperator{}, entered: make(chan struct{}), resume: make(chan struct{})}
	setHTTPTestCreator(s, newHTTPTestCreator(store, op, httpFakeWaiter{}, &httpFakeRegistrar{}, s.cfg, s.logger))
	if err := createHTTPFixtureContainer(store, context.Background(), &environment.Container{ID: "busy", Name: "busy", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	restarted := make(chan error, 1)
	go func() { restarted <- s.lifecycle.Purge(context.Background(), "busy") }()
	defer func() { close(op.resume); <-restarted }()
	select {
	case <-op.entered:
	case <-time.After(time.Second):
		t.Fatal("purge did not acquire operation lock")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- doReq(t, s.Handler(), http.MethodPost, "/v1/containers/busy/wake", "test-token") }()
	select {
	case rec := <-done:
		if rec.Code != 409 || decodeError(t, rec).Error.Code != "CONFLICT" {
			t.Fatalf("busy=%d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("wake waited on busy operation lock")
	}
}

func TestRetiredSessionDoesNotRegisterContainer(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers/absent/session", "test-token", `{"model":"model-a"}`)
	if rec.Code != 404 || decodeError(t, rec).Error.Code != "NOT_FOUND" {
		t.Fatalf("retired=%d %s", rec.Code, rec.Body.String())
	}
	if _, err := fixtureStore(s).GetContainer(context.Background(), "absent"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("retired endpoint registered container: %v", err)
	}
}

func setWakeTestRefs(t *testing.T, store *sqlite.Store, id string) {
	t.Helper()
	if err := store.SetK8sRefs(context.Background(), id, environment.K8sRefs{Deployment: id, Service: id, ConfigMap: id + "-config", VolumeClaims: map[string]string{"workspace": id + "-workspace", "codex-home": id + "-codex", "paseo-home": id + "-paseo"}, IdentitySecret: id + "-paseo-identity", Complete: true, Source: "provisioned"}); err != nil {
		t.Fatal(err)
	}
}
