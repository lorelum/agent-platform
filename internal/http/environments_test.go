package http

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/storage"
)

type admissionRegistryFunc func(context.Context, string) (environment.Image, error)

func (f admissionRegistryFunc) Inspect(ctx context.Context, ref string) (environment.Image, error) {
	return f(ctx, ref)
}

type admissionProbeFunc func(context.Context, string, string, string) error

func (f admissionProbeFunc) ProbeEnvironment(ctx context.Context, ns, image, rt string) error {
	return f(ctx, ns, image, rt)
}

func TestEnvironmentRoutesAuthRegistrationAndReadmission(t *testing.T) {
	s := newTestServer(t, "test-token")
	image := "ghcr.io/tasks/env@sha256:" + strings.Repeat("1", 64)
	rt := "ghcr.io/platform/pi-runtime@sha256:" + strings.Repeat("a", 64)
	if err := s.store.CreateFrameworkImage(t.Context(), &storage.FrameworkImage{Framework: "pi", Repository: "ghcr.io/platform/pi-runtime", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	failure := false
	s.SetEnvironmentService(environment.New(s.store, admissionRegistryFunc(func(_ context.Context, ref string) (environment.Image, error) {
		if strings.Contains(ref, ":baseline-") {
			ref = rt
		}
		return environment.Image{Reference: ref, OS: "linux", Architecture: "amd64"}, nil
	}), admissionProbeFunc(func(context.Context, string, string, string) error {
		if failure {
			return &environment.AdmissionError{Code: "ENVIRONMENT_BASH_UNAVAILABLE", Err: errors.New("private image controlled text")}
		}
		return nil
	}), "admission", []string{"ghcr.io/tasks/"}))
	for _, route := range []struct{ method, path string }{{"GET", "/v1/environments"}, {"GET", "/v1/environments/task"}, {"PUT", "/v1/environments/task"}, {"POST", "/v1/environments/task/admission"}} {
		rec := doReq(t, s.Handler(), route.method, route.path, "")
		if rec.Code != 401 {
			t.Fatalf("anonymous %s: %d", route.path, rec.Code)
		}
	}
	body := `{"image":"` + image + `","dependencies":[{"from":"/opt/deps","to":"app/node_modules"}]}`
	rec := doBodyReq(t, s.Handler(), "PUT", "/v1/environments/task", "test-token", body)
	if rec.Code != 200 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var got environmentView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "task" || got.Image != image || len(got.Admissions) != 1 || !got.Admissions[0].Passed || got.Admissions[0].RuntimeImage != rt {
		t.Fatalf("registered view: %+v", got)
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/environments", "test-token")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), image) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/environments/task", "test-token", body)
	if rec.Code != 200 {
		t.Fatal("idempotent PUT failed")
	}
	failure = true
	rec = doReq(t, s.Handler(), "POST", "/v1/environments/task/admission", "test-token")
	if rec.Code != 422 || decodeError(t, rec).Error.Code != "ENVIRONMENT_BASH_UNAVAILABLE" || strings.Contains(rec.Body.String(), "private image controlled text") {
		t.Fatalf("failed readmission: %d %s", rec.Code, rec.Body.String())
	}
	failure = false
	rec = doReq(t, s.Handler(), "POST", "/v1/environments/task/admission", "test-token")
	if rec.Code != 200 {
		t.Fatalf("readmission: %d %s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/environments/task", "test-token", `{"image":"ghcr.io/tasks/env:latest"}`)
	if rec.Code != 400 || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatal("tag accepted")
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/environments/task", "test-token", `{"image":"`+image+`","unknown":true}`)
	if rec.Code != 400 {
		t.Fatal("unknown field accepted")
	}
}

func TestEnvironmentAdmissionUnconfiguredIsExplicit(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doBodyReq(t, s.Handler(), "PUT", "/v1/environments/task", "test-token", `{}`)
	if rec.Code != 503 || decodeError(t, rec).Error.Code != "ENVIRONMENT_ADMISSION_UNAVAILABLE" {
		t.Fatalf("unconfigured: %d %s", rec.Code, rec.Body.String())
	}
}
