package sqlite

import (
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
)

import "testing"

func TestEnvironmentAdmissionTransactionAndMigration(t *testing.T) {
	store := freshImageStore(t)
	ctx := t.Context()
	e := taskenv.Environment{Name: "task", Image: "image-one", Dependencies: []taskenv.DependencyMapping{}}
	if err := store.SaveEnvironmentAdmission(ctx, e, taskenv.EnvironmentAdmission{Image: e.Image, RuntimeImage: "runtime-one", Passed: true}); err != nil {
		t.Fatal(err)
	}
	first, err := store.GetEnvironment(ctx, e.Name)
	if err != nil || first.Image != e.Image {
		t.Fatal("name not registered")
	}
	e.Image = "image-two"
	if err := store.SaveEnvironmentAdmission(ctx, e, taskenv.EnvironmentAdmission{Image: e.Image, RuntimeImage: "runtime-one", Passed: false, Reason: "ENVIRONMENT_BASH_UNAVAILABLE"}); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetEnvironment(ctx, e.Name)
	if err != nil || current.Image != first.Image {
		t.Fatal("failure switched name")
	}
	failed, err := store.GetEnvironmentAdmission(ctx, e.Image, "runtime-one")
	if err != nil || failed.Passed || failed.Reason != "ENVIRONMENT_BASH_UNAVAILABLE" || failed.CheckedAt == "" {
		t.Fatalf("failed admission not persisted: %+v %v", failed, err)
	}
	if err := store.SaveEnvironmentAdmission(ctx, e, taskenv.EnvironmentAdmission{Image: e.Image, RuntimeImage: "runtime-two", Passed: true}); err != nil {
		t.Fatal(err)
	}
	current, err = store.GetEnvironment(ctx, e.Name)
	if err != nil || current.Image != e.Image || current.UpdatedAt == "" {
		t.Fatal("successful replacement missing")
	}
	admissions, err := store.ListEnvironmentAdmissions(ctx, e.Image)
	if err != nil || len(admissions) != 2 {
		t.Fatalf("combination records: %+v %v", admissions, err)
	}
}
