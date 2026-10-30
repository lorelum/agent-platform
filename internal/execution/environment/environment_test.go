package environment_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
)

type registryFunc func(context.Context, string) (taskenv.Image, error)

func (f registryFunc) Inspect(ctx context.Context, ref string) (taskenv.Image, error) {
	return f(ctx, ref)
}

type probeFunc func(context.Context, string, string, string) error

func (f probeFunc) ProbeEnvironment(ctx context.Context, ns, image, rt string) error {
	return f(ctx, ns, image, rt)
}

func admissionStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "environments.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateFrameworkImage(t.Context(), &taskenv.FrameworkImage{Framework: "pi", Repository: "ghcr.io/platform/pi-runtime", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	return s
}
func digestImage(id string) string { return "ghcr.io/tasks/env@sha256:" + strings.Repeat(id, 64) }

func TestRegistrationCombinationAndImmutableSnapshot(t *testing.T) {
	store := admissionStore(t)
	rt := digestImage("a")
	registry := registryFunc(func(_ context.Context, ref string) (taskenv.Image, error) {
		if strings.Contains(ref, ":baseline-") {
			ref = rt
		}
		return taskenv.Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
	})
	probes := 0
	failure := false
	probe := probeFunc(func(_ context.Context, ns, image, runtimeImage string) error {
		probes++
		if ns != "admission" || runtimeImage != rt {
			t.Fatal("wrong admission snapshot")
		}
		if failure {
			return probeFailure("ENVIRONMENT_BASH_UNAVAILABLE", "missing bash")
		}
		return nil
	})
	service := taskenv.New(store, registry, probe, "admission", []string{"ghcr.io/tasks/"})
	e := taskenv.Environment{Name: "task", Image: digestImage("1"), Dependencies: []taskenv.DependencyMapping{{From: "/opt/deps", To: "app/node_modules"}}}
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
	var rejected *taskenv.AdmissionError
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
	service := taskenv.New(nil, registryFunc(func(context.Context, string) (taskenv.Image, error) {
		t.Fatal("registry called for invalid input")
		return taskenv.Image{}, nil
	}), nil, "admission", []string{"ghcr.io/tasks/"})
	for _, e := range []taskenv.Environment{
		{Name: "task", Image: "ghcr.io/tasks/env:latest"},
		{Name: "task", Image: "ghcr.io/tasks-evil/env@sha256:" + strings.Repeat("1", 64)},
		{Name: "task", Image: digestImage("1"), Dependencies: []taskenv.DependencyMapping{{From: "relative", To: "app"}}},
		{Name: "task", Image: digestImage("1"), Dependencies: []taskenv.DependencyMapping{{From: "/opt/deps", To: "../escape"}}},
		{Name: "task", Image: digestImage("1"), Dependencies: []taskenv.DependencyMapping{{From: "/opt/deps", To: "app"}, {From: "/other", To: "app/lib"}}},
	} {
		if _, err := service.Register(t.Context(), e, false); err == nil {
			t.Fatalf("invalid registration accepted: %+v", e)
		}
	}
}

func TestPlatformRejectedBeforeProbeAndRecorded(t *testing.T) {
	store := admissionStore(t)
	service := taskenv.New(store, registryFunc(func(_ context.Context, ref string) (taskenv.Image, error) {
		if strings.Contains(ref, ":baseline-") {
			return taskenv.Image{Reference: digestImage("a"), OS: "linux", Architecture: "amd64"}, nil
		}
		return taskenv.Image{Reference: ref, OS: "linux", Architecture: "arm64"}, nil
	}), probeFunc(func(context.Context, string, string, string) error {
		t.Fatal("unsupported platform created probe")
		return nil
	}), "admission", []string{"ghcr.io/tasks/"})
	_, err := service.Register(t.Context(), taskenv.Environment{Name: "task", Image: digestImage("1")}, false)
	var rejected *taskenv.AdmissionError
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
		if err := taskenv.ValidatePrefixes([]string{prefix}); err != nil {
			t.Fatalf("valid prefix %q: %v", prefix, err)
		}
	}
	for _, prefix := range []string{"ghcr.io/tasks", "https://ghcr.io/tasks/", "ghcr.io/tasks/../", "", "relative/"} {
		if err := taskenv.ValidatePrefixes([]string{prefix}); err == nil {
			t.Fatalf("invalid prefix %q", prefix)
		}
	}
}

func TestProbeFailureInvalidatesPreviouslyAdmittedCombination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"unavailable", probeFailure("ENVIRONMENT_ADMISSION_UNAVAILABLE", "policy unavailable"), "ENVIRONMENT_ADMISSION_UNAVAILABLE"},
		{"timeout", probeFailure("ENVIRONMENT_ADMISSION_TIMEOUT", "probe timed out"), "ENVIRONMENT_ADMISSION_TIMEOUT"},
		{"canceled", context.Canceled, "ENVIRONMENT_ADMISSION_FAILED"},
		{"infrastructure", errors.New("apiserver unavailable"), "ENVIRONMENT_ADMISSION_FAILED"},
	} {
		for _, force := range []bool{true, false} {
			operation := "changed-dependencies"
			if force {
				operation = "readmission"
			}
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				store := admissionStore(t)
				runtimeImage := digestImage("a")
				registry := registryFunc(func(_ context.Context, ref string) (taskenv.Image, error) {
					if strings.Contains(ref, ":baseline-") {
						ref = runtimeImage
					}
					return taskenv.Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var failure error
				service := taskenv.New(store, registry, probeFunc(func(ctx context.Context, _, _, _ string) error {
					if errors.Is(failure, context.Canceled) {
						cancel()
						return ctx.Err()
					}
					return failure
				}), "admission", []string{"ghcr.io/tasks/"})
				original := taskenv.Environment{Name: "task", Image: digestImage("1"), Dependencies: []taskenv.DependencyMapping{{From: "/opt/deps", To: "app/node_modules"}}}
				if _, err := service.Register(t.Context(), original, false); err != nil {
					t.Fatal(err)
				}
				candidate := original
				if !force {
					candidate.Dependencies = []taskenv.DependencyMapping{{From: "/other/deps", To: "app/node_modules"}}
				}
				failure = tc.err
				if _, err := service.Register(ctx, candidate, force); !errors.Is(err, tc.err) {
					t.Fatalf("probe error not returned: %v", err)
				}
				admission, err := store.GetEnvironmentAdmission(t.Context(), original.Image, runtimeImage)
				if err != nil || admission.Passed || admission.Reason != tc.reason {
					t.Fatalf("previous success not invalidated: %+v %v", admission, err)
				}
				current, err := store.GetEnvironment(t.Context(), original.Name)
				if err != nil || current.Image != original.Image || !slices.Equal(current.Dependencies, original.Dependencies) {
					t.Fatalf("failed probe changed registration: %+v %v", current, err)
				}
				_, _, err = service.Resolve(t.Context(), original.Name)
				var rejected *taskenv.AdmissionError
				if !errors.As(err, &rejected) || rejected.Code != "ENVIRONMENT_NOT_ADMITTED" {
					t.Fatalf("failed combination still resolves: %v", err)
				}
				failure = nil
				if _, err := service.Register(t.Context(), original, true); err != nil {
					t.Fatal(err)
				}
				if _, _, err := service.Resolve(t.Context(), original.Name); err != nil {
					t.Fatalf("successful readmission did not restore resolution: %v", err)
				}
			})
		}
	}
}

func TestPreProbeFailurePreservesAdmission(t *testing.T) {
	for _, stage := range []string{"validation", "runtime", "metadata"} {
		t.Run(stage, func(t *testing.T) {
			store := admissionStore(t)
			failing := false
			registry := registryFunc(func(_ context.Context, ref string) (taskenv.Image, error) {
				isRuntime := strings.Contains(ref, ":baseline-")
				if failing && ((stage == "runtime" && isRuntime) || (stage == "metadata" && !isRuntime)) {
					return taskenv.Image{}, errors.New("registry unavailable")
				}
				if isRuntime {
					ref = digestImage("a")
				}
				return taskenv.Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
			})
			probes := 0
			service := taskenv.New(store, registry, probeFunc(func(context.Context, string, string, string) error { probes++; return nil }), "admission", []string{"ghcr.io/tasks/"})
			e := taskenv.Environment{Name: "task", Image: digestImage("1")}
			if _, err := service.Register(t.Context(), e, false); err != nil {
				t.Fatal(err)
			}
			failing = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			force := true
			if stage == "validation" {
				e.Image = "invalid"
				force = false
			}
			if _, err := service.Register(ctx, e, force); err == nil {
				t.Fatal("pre-probe failure accepted")
			}
			if probes != 1 {
				t.Fatalf("pre-probe failure ran probe: %d", probes)
			}
			admission, err := store.GetEnvironmentAdmission(t.Context(), digestImage("1"), digestImage("a"))
			if err != nil || !admission.Passed {
				t.Fatalf("pre-probe failure overwrote success: %+v %v", admission, err)
			}
			failing = false
			if _, _, err := service.Resolve(t.Context(), "task"); err != nil {
				t.Fatalf("previous admission no longer resolves: %v", err)
			}
		})
	}
}

func probeFailure(code, message string) error {
	return &taskenv.AdmissionError{Code: code, Err: errors.New(message)}
}

func TestCanceledQueuedAdmissionPreservesPreviousResult(t *testing.T) {
	store := admissionStore(t)
	entered, release := make(chan struct{}), make(chan struct{})
	hold := false
	service := taskenv.New(store, registryFunc(func(_ context.Context, ref string) (taskenv.Image, error) {
		if strings.Contains(ref, ":baseline-") {
			ref = digestImage("a")
		}
		return taskenv.Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
	}), probeFunc(func(context.Context, string, string, string) error {
		if hold {
			close(entered)
			<-release
		}
		return nil
	}), "admission", []string{"ghcr.io/tasks/"})
	e := taskenv.Environment{Name: "task", Image: digestImage("1")}
	if _, err := service.Register(t.Context(), e, false); err != nil {
		t.Fatal(err)
	}
	hold = true
	finished := make(chan error, 1)
	go func() {
		_, err := service.Register(t.Context(), e, true)
		finished <- err
	}()
	<-entered
	defer func() {
		close(release)
		if err := <-finished; err != nil {
			t.Errorf("active admission failed: %v", err)
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := service.Register(ctx, e, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued cancellation: %v", err)
	}
	admission, err := store.GetEnvironmentAdmission(t.Context(), e.Image, digestImage("a"))
	if err != nil || !admission.Passed {
		t.Fatalf("canceled queue changed admission: %+v %v", admission, err)
	}
}
