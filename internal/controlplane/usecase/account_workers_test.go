package usecase_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"testing"
	"time"
)

func TestDisableNeverWaitsAndRestoreUsesActualReleaseAttribution(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	users, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := users.Initialize(ctx, "admin", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := users.Create(ctx, admin.ID, "member")
	if err != nil {
		t.Fatal(err)
	}
	owner := accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: issued.User.ID})
	op := &fakeOperator{scaleErr: errors.New("scale unavailable")}
	creator, lifecycle := newLifecycleServices(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	for _, fixture := range []struct{ id, status string }{{"busy", "running"}, {"free", "running"}, {"bad", "running"}, {"manual", "running"}, {"old-released", "released"}, {"old-failed", "failed"}} {
		worker := &environment.Container{ID: fixture.id, Name: fixture.id, Framework: "codex", Status: fixture.status}
		if err := createFixtureContainer(store, owner, worker); err != nil {
			t.Fatal(err)
		}
		if fixture.id == "free" {
			var refs environment.K8sRefs
			if err := json.Unmarshal([]byte(worker.K8sRefsJSON), &refs); err != nil {
				t.Fatal(err)
			}
			refs.Complete = true
			if err := store.SetK8sRefs(ctx, worker.ID, refs); err != nil {
				t.Fatal(err)
			}
		}
	}
	unlock := lifecycle.Lock("busy")
	defer unlock()
	done := make(chan usecase.UserEnabledResult, 1)
	failed := make(chan error, 1)
	go func() {
		result, err := creator.SetUserEnabled(ctx, users, admin.ID, issued.User.ID, false)
		if err != nil {
			failed <- err
			return
		}
		done <- result
	}()
	var result usecase.UserEnabledResult
	select {
	case result = <-done:
	case err := <-failed:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("disable waited for a held worker lock")
	}
	if result.User.Enabled {
		t.Fatal("account not independently disabled")
	}
	effects := map[string]usecase.WorkerAccountEffect{}
	for _, item := range result.Workers {
		effects[item.ID] = item
	}
	if effects["busy"].Outcome != "busy" || !effects["free"].Accepted || effects["free"].Scale != "failed" || !effects["free"].RestorePending {
		t.Fatal("busy/scale failure was misreported")
	}
	if _, err := creator.SetUserEnabled(ctx, users, admin.ID, issued.User.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Release(ctx, "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := users.ResetPassword(ctx, admin.ID, issued.User.ID); err != nil {
		t.Fatal(err)
	}
	result, err = creator.SetUserEnabled(ctx, users, admin.ID, issued.User.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range result.Workers {
		effects[item.ID] = item
	}
	if !result.User.Enabled || effects["free"].Status != "creating" || effects["bad"].Outcome != "failed" || !effects["bad"].RestorePending {
		t.Fatal("enable lost pending selection or hid partial wake failure")
	}
	for _, id := range []string{"old-released", "old-failed", "manual"} {
		worker := mustContainer(t, store, id)
		if worker.Status != "released" || worker.DisabledRelease {
			t.Fatal("pre-existing released/failed worker was selected for restore")
		}
	}
}
