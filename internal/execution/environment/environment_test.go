package environment

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/storage"
)

type registryFunc func(context.Context, string) (Image, error)

func (f registryFunc) Inspect(ctx context.Context, ref string) (Image, error) { return f(ctx, ref) }

type probeFunc func(context.Context, string, string, string) error

func (f probeFunc) ProbeEnvironment(ctx context.Context, ns, image, rt string) error {
	return f(ctx, ns, image, rt)
}

func admissionStore(t *testing.T) *storage.Store {
	t.Helper()
	s, err := storage.Open(t.Context(), filepath.Join(t.TempDir(), "environments.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateFrameworkImage(t.Context(), &storage.FrameworkImage{Framework: "pi", Repository: "ghcr.io/platform/pi-runtime", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	return s
}
func digestImage(id string) string { return "ghcr.io/tasks/env@sha256:" + strings.Repeat(id, 64) }

func TestRegistrationCombinationAndImmutableSnapshot(t *testing.T) {
	store := admissionStore(t)
	rt := digestImage("a")
	registry := registryFunc(func(_ context.Context, ref string) (Image, error) {
		if strings.Contains(ref, ":baseline-") {
			ref = rt
		}
		return Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
	})
	probes := 0
	failure := false
	probe := probeFunc(func(_ context.Context, ns, image, runtimeImage string) error {
		probes++
		if ns != "admission" || runtimeImage != rt {
			t.Fatal("wrong admission snapshot")
		}
		if failure {
			return reject("ENVIRONMENT_BASH_UNAVAILABLE", "missing bash")
		}
		return nil
	})
	service := New(store, registry, probe, "admission", []string{"ghcr.io/tasks/"})
	e := storage.Environment{Name: "task", Image: digestImage("1"), Dependencies: []storage.DependencyMapping{{From: "/opt/deps", To: "app/node_modules"}}}
	first, err := service.Register(t.Context(), e, false)
	if err != nil {
		t.Fatal(err)
	}
	accepted, acceptedRuntime, err := service.Resolve(t.Context(), "task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Register(t.Context(), e, false); err != nil || probes != 1 {
		t.Fatalf("idempotent registration: probes=%d err=%v", probes, err)
	}
	e.Image = digestImage("2")
	failure = true
	if _, err := service.Register(t.Context(), e, false); err == nil {
		t.Fatal("failed image admitted")
	}
	current, err := store.GetEnvironment(t.Context(), "task")
	if err != nil || current.Image != first.Image {
		t.Fatal("failed admission changed name")
	}
	failure = false
	if _, err := service.Register(t.Context(), e, false); err != nil {
		t.Fatal(err)
	}
	// Readmission acts on the current name, even if an earlier lookup is stale.
	if _, err := service.Register(t.Context(), first, true); err != nil {
		t.Fatal(err)
	}
	current, err = store.GetEnvironment(t.Context(), "task")
	if err != nil || current.Image != e.Image {
		t.Fatal("readmission reverted a newer registration")
	}
	if accepted.Image != first.Image || acceptedRuntime != rt {
		t.Fatal("accepted digests changed")
	}
	rt = digestImage("b")
	_, _, err = service.Resolve(t.Context(), "task")
	var rejected *AdmissionError
	if !errors.As(err, &rejected) || rejected.Code != "ENVIRONMENT_NOT_ADMITTED" {
		t.Fatalf("new runtime reused old admission: %v", err)
	}
	if _, err := service.Register(t.Context(), e, true); err != nil {
		t.Fatal(err)
	}
	resolved, newRuntime, err := service.Resolve(t.Context(), "task")
	if err != nil || resolved.Image != e.Image || newRuntime != rt {
		t.Fatalf("readmitted combination: %+v %s %v", resolved, newRuntime, err)
	}
}

func TestRegistrationValidationNeverCallsExternalDependencies(t *testing.T) {
	service := New(nil, registryFunc(func(context.Context, string) (Image, error) {
		t.Fatal("registry called for invalid input")
		return Image{}, nil
	}), nil, "admission", []string{"ghcr.io/tasks/"})
	for _, e := range []storage.Environment{
		{Name: "task", Image: "ghcr.io/tasks/env:latest"},
		{Name: "task", Image: "ghcr.io/tasks-evil/env@sha256:" + strings.Repeat("1", 64)},
		{Name: "task", Image: digestImage("1"), Dependencies: []storage.DependencyMapping{{From: "relative", To: "app"}}},
		{Name: "task", Image: digestImage("1"), Dependencies: []storage.DependencyMapping{{From: "/opt/deps", To: "../escape"}}},
		{Name: "task", Image: digestImage("1"), Dependencies: []storage.DependencyMapping{{From: "/opt/deps", To: "app"}, {From: "/other", To: "app/lib"}}},
	} {
		if _, err := service.Register(t.Context(), e, false); err == nil {
			t.Fatalf("invalid registration accepted: %+v", e)
		}
	}
}

func TestPlatformRejectedBeforeProbeAndRecorded(t *testing.T) {
	store := admissionStore(t)
	service := New(store, registryFunc(func(_ context.Context, ref string) (Image, error) {
		if strings.Contains(ref, ":baseline-") {
			return Image{Reference: digestImage("a"), OS: "linux", Architecture: "amd64"}, nil
		}
		return Image{Reference: ref, OS: "linux", Architecture: "arm64"}, nil
	}), probeFunc(func(context.Context, string, string, string) error {
		t.Fatal("unsupported platform created probe")
		return nil
	}), "admission", []string{"ghcr.io/tasks/"})
	_, err := service.Register(t.Context(), storage.Environment{Name: "task", Image: digestImage("1")}, false)
	var rejected *AdmissionError
	if !errors.As(err, &rejected) || rejected.Code != "ENVIRONMENT_PLATFORM_UNSUPPORTED" {
		t.Fatalf("platform rejection: %v", err)
	}
	admission, err := store.GetEnvironmentAdmission(t.Context(), digestImage("1"), digestImage("a"))
	if err != nil || admission.Passed || admission.Reason != "ENVIRONMENT_PLATFORM_UNSUPPORTED" {
		t.Fatalf("failed result missing: %+v %v", admission, err)
	}
}

func TestRegistryPrefixConfiguration(t *testing.T) {
	for _, prefix := range []string{"ghcr.io/", "ghcr.io/tasks/", "registry.example:5000/tasks/"} {
		if err := ValidatePrefixes([]string{prefix}); err != nil {
			t.Fatalf("valid prefix %q: %v", prefix, err)
		}
	}
	for _, prefix := range []string{"ghcr.io/tasks", "https://ghcr.io/tasks/", "ghcr.io/tasks/../", "", "relative/"} {
		if err := ValidatePrefixes([]string{prefix}); err == nil {
			t.Fatalf("invalid prefix %q", prefix)
		}
	}
}
