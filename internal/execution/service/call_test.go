package service

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/storage"
)

func TestExecutionCallValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Request)
		input  map[string]string
	}{
		{"missing timeout", func(r *Request) { r.TimeoutSeconds = 0 }, nil},
		{"excess timeout", func(r *Request) { r.TimeoutSeconds = 3601 }, nil},
		{"protocol membership", func(r *Request) { r.Protocol = "messages" }, nil},
		{"model membership", func(r *Request) { r.Model = "other" }, nil},
		{"absolute prompt", func(r *Request) { r.PromptFile = "/inputs/prompt.md" }, nil},
		{"prompt traversal", func(r *Request) { r.PromptFile = "inputs/../workspace/a.txt" }, nil},
		{"missing prompt", func(r *Request) { r.PromptFile = "inputs/missing" }, nil},
		{"odd args", func(r *Request) { r.PiArgs = []string{"--skill"} }, nil},
		{"prompt override", func(r *Request) { r.PiArgs = []string{"--prompt-file", "inputs/prompt.md"} }, nil},
		{"arbitrary command", func(r *Request) { r.PiArgs = []string{"--command", "sh"} }, nil},
		{"workspace skill", func(r *Request) { r.PiArgs = []string{"--skill", "workspace/a.txt"} }, nil},
		{"escaped session", func(r *Request) { r.PiArgs = []string{"--session", "../session/a"} }, nil},
		{"missing session file", func(r *Request) { r.PiArgs = []string{"--session", "session/missing"} }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			r := goodRequest()
			tc.change(&r)
			if _, _, err := f.svc.Accept(t.Context(), "bench", tc.name, r, goodInput(t)); err == nil {
				t.Fatal("invalid call accepted")
			}
			if active, used, err := f.store.ExecutionAccounting(t.Context()); err != nil || active != 0 || used != 0 {
				t.Fatalf("invalid call changed accounting: %d %d %v", active, used, err)
			}
			if fileCount(t, f.dir, KindInput) != 0 {
				t.Fatal("invalid call wrote input")
			}
		})
	}
}

func TestCallSnapshotAndIdempotency(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.svc.cpImage = envImage
	deps := []storage.DependencyMapping{{From: "/deps", To: "app/deps"}}
	if err := f.store.SaveEnvironmentAdmission(ctx, storage.Environment{Name: "task", Image: envImage, Dependencies: deps}, storage.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	r := goodRequest()
	r.PiArgs = []string{"--session", "session/state.jsonl", "--skill", "inputs/skill.md", "--thinking", "low"}
	input := tgz(t, map[string]string{"inputs/prompt.md": "do it", "inputs/skill.md": "skill", "session/state.jsonl": "session", "workspace/a": "x"})
	e, _, err := f.svc.Accept(ctx, "bench", "call", r, input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.Call, r.ExecutionCall) || !reflect.DeepEqual(e.Dependencies, deps) || e.CPImage != envImage {
		t.Fatalf("snapshot: %+v", e)
	}
	args := wrapperArgs(e.Call)
	if !reflect.DeepEqual(args, []string{"--prompt-file", "/inputs/prompt.md", "--session", "/session/state.jsonl", "--skill", "/inputs/skill.md", "--thinking", "low"}) {
		t.Fatalf("paths: %v", args)
	}
	deps[0].To = "changed"
	if err := f.store.SaveEnvironmentAdmission(ctx, storage.Environment{Name: "task", Image: envImage, Dependencies: deps}, storage.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	f.svc.cpImage = rtImage
	replay, created, err := f.svc.Accept(ctx, "bench", "call", r, input)
	if err != nil || created || replay.Dependencies[0].To != "app/deps" || replay.CPImage != envImage {
		t.Fatalf("mutated snapshot: %+v %v", replay, err)
	}
	for _, change := range []func(*Request){func(r *Request) { r.TimeoutSeconds++ }, func(r *Request) { r.Protocol = "chat" }, func(r *Request) {
		r.PiArgs = []string{"--skill", "inputs/skill.md", "--session", "session/state.jsonl", "--thinking", "low"}
	}} {
		changed := r
		change(&changed)
		if _, _, err := f.svc.Accept(ctx, "bench", "call", changed, input); !errors.Is(err, storage.ErrIdempotencyConflict) {
			t.Fatalf("changed call replay: %v", err)
		}
	}
}

func TestPiScalarArgumentsPreserveNativeSemantics(t *testing.T) {
	f := newFixture(t)
	r := goodRequest()
	r.PiArgs = []string{"--thinking", "max", "--tools", "custom_*,read"}
	e, _, err := f.svc.Accept(t.Context(), "bench", "native", r, goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.Call.PiArgs, r.PiArgs) {
		t.Fatal("native scalar values changed")
	}
	r.PiArgs = []string{"--tools", ""}
	if _, _, err := f.svc.Accept(t.Context(), "bench", "no-tools", r, goodInput(t)); err != nil {
		t.Fatalf("native empty tools selection rejected: %v", err)
	}
}
